package imagenorm

import (
	"bytes"
	"encoding/binary"
)

// exifOrientation returns the EXIF Orientation (1..8) of a JPEG, or 1 when it
// cannot be found or parsed. It only tells a re-encode how to rotate the pixels;
// it never decides whether a file is clean (see clean.go), so a parse failure
// costs a sideways photo, not a leaked location. Every read is bounds-checked
// against its segment; hostile input must degrade to 1, not panic.
func exifOrientation(b []byte) int {
	p := 2 // after SOI
	for p+4 <= len(b) {
		if b[p] != 0xFF {
			return 1
		}
		m := b[p+1]
		switch {
		case m == 0xFF:
			p++
			continue
		case m == 0xD8 || m == 0x01 || (m >= 0xD0 && m <= 0xD7):
			p += 2
			continue
		case m == 0xDA || m == 0xD9: // scan data or EOI: metadata is behind us
			return 1
		}
		n := int(binary.BigEndian.Uint16(b[p+2:]))
		if n < 2 || p+2+n > len(b) {
			return 1
		}
		seg := b[p+4 : p+2+n]
		p += 2 + n
		if m == 0xE1 && bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
			if o := tiffOrientation(seg[6:]); o != 1 {
				return o
			}
		}
	}
	return 1
}

// tiffOrientation reads tag 0x0112 from IFD0 of an EXIF TIFF block.
func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	off := int(bo.Uint32(t[4:]))
	if off < 8 || off+2 > len(t) {
		return 1
	}
	count := int(bo.Uint16(t[off:]))
	for i := 0; i < count; i++ {
		e := off + 2 + i*12
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:]) == 0x0112 && bo.Uint16(t[e+2:]) == 3 {
			if o := int(bo.Uint16(t[e+8:])); o >= 1 && o <= 8 {
				return o
			}
			return 1
		}
	}
	return 1
}
