package imagenorm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"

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
		return cfg, fmt.Errorf("%w: reading header: %v", ErrUnsupported, err)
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
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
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
