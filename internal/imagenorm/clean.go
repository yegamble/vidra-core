package imagenorm

import "encoding/binary"

// The walkers below decide whether the caller's bytes may be returned as-is.
// They are an ALLOW-list that fails closed: any segment, chunk, flag or trailing
// byte they do not positively recognise means "not clean", and not clean means
// re-encode, which is always the safe direction. They never gate decoding, so a
// bug here can only cost a needless re-encode.

// cleanJPEG: before the scan only SOI, APP0, APP2 (ICC), APP14, DQT, DHT, SOFn
// and DRI; scans may be followed by DHT/DQT/DRI/SOS; EOI must be the last byte.
func cleanJPEG(b []byte) bool {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return false
	}
	p, inScan := 2, false
	for p+2 <= len(b) {
		if b[p] != 0xFF {
			if !inScan {
				return false
			}
			p++ // entropy-coded data
			continue
		}
		m := b[p+1]
		if inScan {
			if m == 0x00 || (m >= 0xD0 && m <= 0xD7) { // stuffed byte / restart
				p += 2
				continue
			}
		}
		if m == 0xD9 {
			return p+2 == len(b)
		}
		allowed := m == 0xE0 || m == 0xE2 || m == 0xEE || m == 0xDB || m == 0xC4 || m == 0xDD || m == 0xDA ||
			(m >= 0xC0 && m <= 0xCF && m != 0xC8 && m != 0xCC)
		if !allowed || p+4 > len(b) {
			return false
		}
		n := int(binary.BigEndian.Uint16(b[p+2:]))
		if n < 2 || p+2+n > len(b) {
			return false
		}
		p += 2 + n
		inScan = m == 0xDA
	}
	return false
}

// cleanPNG: critical chunks plus tRNS gAMA cHRM sRGB iCCP sBIT bKGD pHYs; IEND last.
func cleanPNG(b []byte) bool {
	const sigLen = 8
	for p := sigLen; p+12 <= len(b); {
		n := int64(binary.BigEndian.Uint32(b[p:]))
		typ := string(b[p+4 : p+8])
		end := int64(p) + 12 + n
		if end > int64(len(b)) {
			return false
		}
		switch typ {
		case "IHDR", "PLTE", "IDAT", "tRNS", "gAMA", "cHRM", "sRGB", "iCCP", "sBIT", "bKGD", "pHYs":
		case "IEND":
			return end == int64(len(b))
		default:
			return false
		}
		p = int(end)
	}
	return false
}

const (
	webpICC   = 0x20
	webpAlpha = 0x10
	webpExif  = 0x08
	webpXMP   = 0x04
	webpAnim  = 0x02
)

// webpFlags returns the VP8X flags byte, or 0,false for a simple (or malformed) file.
func webpFlags(b []byte) (byte, bool) {
	if len(b) >= 30 && string(b[12:16]) == "VP8X" {
		return b[20], true
	}
	return 0, false
}

// cleanWebP: a simple file is RIFF + exactly one VP8/VP8L chunk; an extended one
// is VP8X with EXIF/XMP/animation flags clear and only ICCP/ALPH/VP8/VP8L chunks.
// The RIFF size must account for every byte of the file.
func cleanWebP(b []byte) bool {
	if len(b) < 20 || int64(binary.LittleEndian.Uint32(b[4:]))+8 != int64(len(b)) {
		return false
	}
	flags, ext := webpFlags(b)
	if ext && (flags&(webpExif|webpXMP|webpAnim) != 0 || flags&^byte(webpICC|webpAlpha) != 0) {
		return false
	}
	chunks, pixels := 0, 0
	for p := 12; p < len(b); {
		if p+8 > len(b) {
			return false
		}
		n := int64(binary.LittleEndian.Uint32(b[p+4:]))
		end := int64(p) + 8 + n + n&1
		if end > int64(len(b)) {
			return false
		}
		switch string(b[p : p+4]) {
		case "VP8 ", "VP8L":
			pixels++
		case "VP8X":
			if !ext || chunks != 0 || n != 10 {
				return false
			}
		case "ICCP", "ALPH":
			if !ext {
				return false
			}
		default:
			return false
		}
		chunks++
		p = int(end)
	}
	return pixels == 1 && (ext || chunks == 1)
}

func isClean(f format, b []byte) bool {
	switch f {
	case fmtJPEG:
		return cleanJPEG(b)
	case fmtPNG:
		return cleanPNG(b)
	case fmtWebP:
		return cleanWebP(b)
	}
	return false
}
