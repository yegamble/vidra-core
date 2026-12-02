package imagenorm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"

	"golang.org/x/image/webp"
)

type format int

const (
	fmtUnknown format = iota
	fmtJPEG
	fmtPNG
	fmtWebP
)

// sniff decides the format from magic bytes only. A file name or a client
// supplied content type is attacker-controlled: an SVG or GIF renamed to .png
// must not slip past a gate that trusted either.
func sniff(b []byte) format {
	switch {
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return fmtJPEG
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return fmtPNG
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return fmtWebP
	}
	return fmtUnknown
}

// readConfig and decode both go through the sniffed format's OWN package, never
// the image.* registry and never a hand parser: the size gate must be computed
// by the very parser that will then allocate the pixels, or the two can
// disagree about how big the image is.
func readConfig(f format, b []byte) (cfg image.Config, err error) {
	r := bytes.NewReader(b)
	switch f {
	case fmtJPEG:
		cfg, err = jpeg.DecodeConfig(r)
	case fmtPNG:
		cfg, err = png.DecodeConfig(r)
	case fmtWebP:
		cfg, err = webp.DecodeConfig(r)
	}
	if err != nil {
		// The decoder's message stays out of the error: it can quote input bytes
		// and callers log or echo errors.
		slog.Debug("imagenorm: unreadable header", "err", err)
		return cfg, fmt.Errorf("%w: header", ErrUnsupported)
	}
	return cfg, nil
}

func decode(f format, b []byte) (img image.Image, err error) {
	r := bytes.NewReader(b)
	switch f {
	case fmtJPEG:
		img, err = jpeg.Decode(r)
	case fmtPNG:
		img, err = png.Decode(r)
	case fmtWebP:
		img, err = webp.Decode(r)
	}
	if err != nil {
		slog.Debug("imagenorm: undecodable image", "err", err)
		return nil, fmt.Errorf("%w: decode", ErrUnsupported)
	}
	return img, nil
}

// webpAnimated reads the VP8X animation flag. It can only REFUSE a file.
func webpAnimated(b []byte) bool {
	return len(b) >= 30 && string(b[12:16]) == "VP8X" && b[20]&0x02 != 0
}

// jpegBaseline is true only when a strict marker walk positively finds a
// sequential (SOF0/SOF1) frame header before any scan. Anything odd (fill bytes,
// a progressive or lossless SOF, a truncated segment) is false, and false selects
// the larger progressive memory figure: the walk can only lower a weight by
// proving the cheap case, never by failing to see the expensive one.
func jpegBaseline(b []byte) bool {
	for p := 2; p+4 <= len(b) && b[p] == 0xFF; {
		m := b[p+1]
		if m == 0xC0 || m == 0xC1 {
			return true
		}
		if m == 0xFF || m == 0x00 || m == 0x01 || (m >= 0xC2 && m <= 0xCF && m != 0xC4) || (m >= 0xD0 && m <= 0xDA) {
			return false
		}
		n := int(binary.BigEndian.Uint16(b[p+2:]))
		if n < 2 || p+2+n > len(b) {
			return false
		}
		p += 2 + n
	}
	return false
}

// maxScans caps the SOS segments in a JPEG. Decode time scales with the number
// of scans, not pixels, and the decoder cannot be interrupted, so a file of a few
// hundred KB with thousands of scans pins a CPU for minutes. Real progressive
// encoders emit about 10 (libjpeg's default colour script is 10 scans; the
// jpegtran and cjpeg -progressive outputs checked while writing this had 10), and
// 64 leaves room for custom scripts.
const maxScans = 64

// jpegScans walks the whole marker stream once, in time linear in len(b), and
// returns the number of SOS segments (stopping with a count over maxScans as soon
// as the cap is passed). Entropy-coded data is skipped to the next real marker
// (FF00 stuffing and RSTn are data). It fails closed: anything it cannot parse
// reports ok=false, because an unparseable stream cannot be costed.
func jpegScans(b []byte) (n int, ok bool) {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 0, false
	}
	for p := 2; ; {
		for p+1 < len(b) && b[p] == 0xFF && b[p+1] == 0xFF { // fill bytes
			p++
		}
		if p+2 > len(b) || b[p] != 0xFF {
			return 0, false
		}
		m := b[p+1]
		p += 2
		switch {
		case m == 0xD9:
			return n, true
		case m == 0x00:
			return 0, false
		case m == 0x01 || (m >= 0xD0 && m <= 0xD8): // standalone markers
			continue
		}
		if p+2 > len(b) {
			return 0, false
		}
		l := int(binary.BigEndian.Uint16(b[p:]))
		if l < 2 || p+l > len(b) {
			return 0, false
		}
		p += l
		if m != 0xDA {
			continue
		}
		if n++; n > maxScans {
			return n, true
		}
		for { // entropy-coded data
			i := bytes.IndexByte(b[p:], 0xFF)
			if i < 0 || p+i+1 >= len(b) {
				return 0, false
			}
			p += i
			if nb := b[p+1]; nb == 0x00 || (nb >= 0xD0 && nb <= 0xD7) {
				p += 2
				continue
			}
			break
		}
	}
}
