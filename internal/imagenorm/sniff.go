package imagenorm

import (
	"bytes"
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

func (f format) meta() (contentType, ext string) {
	switch f {
	case fmtJPEG:
		return "image/jpeg", ".jpg"
	case fmtPNG:
		return "image/png", ".png"
	}
	return "image/webp", ".webp"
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
