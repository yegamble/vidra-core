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

// maxScans caps the SOS segments in a progressive JPEG. Decode time scales with
// the number of scans, not pixels, and the decoder cannot be interrupted.
// Encoders seen while writing this emit 10 (libjpeg's colour script, jpegtran,
// ImageMagick), 6 (gray) and 18 (4-component CMYK); 32 leaves headroom over
// those. A scan-optimising encoder with a longer custom script would be refused;
// no such output was available here to check, so the cap is a judgement, not a
// measurement of real files. Sequential (SOF0/SOF1) frames are held to a much
// tighter rule: each component in exactly one scan.
const maxScans = 32

// jpegInfo is what one strict walk of a JPEG learns.
type jpegInfo struct {
	ok       bool // the whole stream parsed, ended in EOI, and passed the scan rules
	scans    int  // SOS segments seen (the walk stops just past maxScans)
	ncomp    int  // frame components
	baseline bool // the frame header is SOF0/SOF1 (sequential)
	jfif     bool // the decoder's final JFIF flag: the LAST APP0 with a >= 5 byte payload is "JFIF\0"
	rgb      bool // the decoder's final isRGB() judgement for a 3-component frame (see below)
}

// inspectJPEG walks the whole marker stream once, in time linear in len(b).
// Entropy-coded data is skipped to the next real marker (FF00 stuffing and RSTn
// are data). It fails closed: anything it cannot parse, a second frame header, a
// scan naming an unknown component, or a sequential frame scanning a component
// other than exactly once, reports ok=false, because such a stream cannot be
// costed (or, for repeated sequential scans, only multiplies decode time).
func inspectJPEG(b []byte) (info jpegInfo) {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return info
	}
	var ids, used [4]int
	sof, adobe, adobeTransform := false, false, 0
	for p := 2; ; {
		for p+1 < len(b) && b[p] == 0xFF && b[p+1] == 0xFF { // fill bytes
			p++
		}
		if p+2 > len(b) || b[p] != 0xFF {
			return jpegInfo{}
		}
		m := b[p+1]
		p += 2
		switch {
		case m == 0xD9:
			if !sof {
				return jpegInfo{}
			}
			if info.baseline {
				for i := 0; i < info.ncomp; i++ {
					if used[i] != 1 {
						return jpegInfo{}
					}
				}
			}
			// image/jpeg's isRGB(), on the FINAL marker state: not JFIF, and either
			// an Adobe transform of 0 or the component ids spelling R, G, B.
			adobeRGB := adobe && adobeTransform == 0
			idsRGB := ids[0] == 'R' && ids[1] == 'G' && ids[2] == 'B'
			info.rgb = info.ncomp == 3 && !info.jfif && (adobeRGB || idsRGB)
			info.ok = true
			return info
		case m == 0x00:
			return jpegInfo{}
		case m == 0x01 || (m >= 0xD0 && m <= 0xD8): // standalone markers
			continue
		}
		if p+2 > len(b) {
			return jpegInfo{}
		}
		l := int(binary.BigEndian.Uint16(b[p:]))
		if l < 2 || p+l > len(b) {
			return jpegInfo{}
		}
		seg := b[p+2 : p+l]
		p += l
		switch {
		case m == 0xEE: // the decoder keeps the LAST "Adobe" APP14 of 12+ bytes
			if len(seg) >= 12 && string(seg[:5]) == "Adobe" {
				adobe, adobeTransform = true, int(seg[11])
			}
		case m == 0xE0:
			if len(seg) >= 5 {
				info.jfif = string(seg[:5]) == "JFIF\x00"
			}
		case m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC: // frame header
			if sof || len(seg) < 6 {
				return jpegInfo{}
			}
			nc := int(seg[5])
			if nc < 1 || nc > 4 || len(seg) != 6+3*nc {
				return jpegInfo{}
			}
			sof, info.ncomp, info.baseline = true, nc, m == 0xC0 || m == 0xC1
			for i := 0; i < nc; i++ {
				ids[i] = int(seg[6+3*i])
			}
		case m == 0xDA:
			if !sof || len(seg) < 1 {
				return jpegInfo{}
			}
			ns := int(seg[0])
			if ns < 1 || ns > info.ncomp || len(seg) != 1+2*ns+3 {
				return jpegInfo{}
			}
			for k := 0; k < ns; k++ {
				i := 0
				for i < info.ncomp && ids[i] != int(seg[1+2*k]) {
					i++
				}
				if i == info.ncomp {
					return jpegInfo{}
				}
				if used[i]++; info.baseline && used[i] > 1 {
					return jpegInfo{}
				}
			}
			if info.scans++; info.scans > maxScans {
				info.ok = true
				return info
			}
			for { // entropy-coded data
				i := bytes.IndexByte(b[p:], 0xFF)
				if i < 0 || p+i+1 >= len(b) {
					return jpegInfo{}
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
}

// webpNeedsGroupTerm reports whether the decoder may build Huffman groups from
// the file. The decoder skips chunks it does not recognise, so lossless data
// (a VP8L main image, or VP8L-compressed ALPH alpha) can sit behind any of them:
// the answer comes from walking EVERY chunk, and is false only when that walk
// completes cleanly and finds neither a VP8L nor an ALPH chunk anywhere. Anything
// unparseable keeps the term on (a walk may lower a weight only by proving the
// cheap case).
func webpNeedsGroupTerm(b []byte) bool {
	for p := 12; p < len(b); {
		if p+8 > len(b) {
			return true
		}
		switch string(b[p : p+4]) {
		case "VP8L", "ALPH":
			return true
		}
		end := int64(p) + 8 + int64(binary.LittleEndian.Uint32(b[p+4:]))
		end += end & 1 // chunks are padded to even size
		if end > int64(len(b)) {
			return true
		}
		p = int(end)
	}
	return false
}
