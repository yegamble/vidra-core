package imagenorm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
)

type format int

const (
	fmtUnknown format = iota
	fmtJPEG
	fmtPNG
	fmtWebP
)

var pngSig = []byte("\x89PNG\r\n\x1a\n")

// sniff decides the format from magic bytes only. A file name or a client
// supplied content type is attacker-controlled: an SVG or GIF renamed to .png
// must not slip past a gate that trusted either.
func sniff(b []byte) format {
	switch {
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return fmtJPEG
	case bytes.HasPrefix(b, pngSig):
		return fmtPNG
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return fmtWebP
	}
	return fmtUnknown
}

func (f format) meta() (contentType, ext string) {
	switch f {
	case fmtJPEG:
		return "image/jpeg", ".jpg"
	case fmtPNG:
		return "image/png", ".png"
	}
	return "image/webp", ".webp"
}

// readConfig returns the header dimensions without decoding pixels. WebP with a
// VP8X chunk is read by hand: the canvas size is right there, and the stdlib
// decoder rejects animated files that we still want to size-check.
func readConfig(f format, b []byte) (image.Config, error) {
	if f == fmtWebP {
		if w, h, _, ok := vp8x(b); ok {
			return image.Config{Width: w, Height: h}, nil
		}
	}
	if f == fmtJPEG {
		// The stdlib stops at SOF only when a JFIF header came first; without
		// one it keeps reading toward the scan, so read the frame header by hand.
		if w, h, ok := jpegSize(b); ok {
			return image.Config{Width: w, Height: h}, nil
		}
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return cfg, fmt.Errorf("%w: reading header: %v", ErrUnsupported, err)
	}
	return cfg, nil
}

// vp8x parses a leading VP8X chunk: canvas size and the animation flag bit.
func vp8x(b []byte) (w, h int, animated, ok bool) {
	if len(b) < 30 || string(b[12:16]) != "VP8X" {
		return 0, 0, false, false
	}
	animated = b[20]&0x02 != 0
	w = 1 + (int(b[24]) | int(b[25])<<8 | int(b[26])<<16)
	h = 1 + (int(b[27]) | int(b[28])<<8 | int(b[29])<<16)
	return w, h, animated, true
}

// isAnimated reports whether flattening to one frame would destroy content.
func isAnimated(f format, b []byte) bool {
	switch f {
	case fmtWebP:
		_, _, anim, _ := vp8x(b)
		return anim
	case fmtPNG:
		// APNG puts acTL before the first IDAT; walk chunk headers only.
		for p := len(pngSig); p+8 <= len(b); {
			n := int(binary.BigEndian.Uint32(b[p:]))
			switch string(b[p+4 : p+8]) {
			case "acTL":
				return true
			case "IDAT":
				return false
			}
			p += 12 + n
			if n < 0 || p < 0 {
				return false
			}
		}
	}
	return false
}

// jpegSize finds the first SOF segment and returns its dimensions.
func jpegSize(b []byte) (w, h int, ok bool) {
	for p := 2; p+4 <= len(b) && b[p] == 0xFF; {
		m := b[p+1]
		switch {
		case m == 0xFF:
			p++
			continue
		case m == 0xD8 || m == 0x01 || (m >= 0xD0 && m <= 0xD7):
			p += 2
			continue
		case m == 0xDA || m == 0xD9:
			return 0, 0, false
		}
		n := int(binary.BigEndian.Uint16(b[p+2:]))
		if n < 2 || p+2+n > len(b) {
			return 0, 0, false
		}
		if m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC {
			if n < 8 {
				return 0, 0, false
			}
			return int(binary.BigEndian.Uint16(b[p+7:])), int(binary.BigEndian.Uint16(b[p+5:])), true
		}
		p += 2 + n
	}
	return 0, 0, false
}
