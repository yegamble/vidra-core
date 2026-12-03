package imagebackfill

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
)

// shape is what one streaming pass over a stored image learns without decoding
// a single pixel.
type shape struct {
	format string // "jpeg", "png" or "other"
	w, h   int    // header dimensions; 0 when format is "other"
	// clean means the container holds nothing but pixel data and nothing follows
	// it: the fingerprint of an image this server's own encoder wrote. That is
	// what makes the backfill idempotent without a ledger — imagenorm's output
	// is, by construction, clean (Go's JPEG and PNG encoders emit no APPn/COM
	// segment and no ancillary chunk), so a second run recognises it and skips.
	// An in-bound JPEG that still carries EXIF (GPS included) is NOT clean, and
	// is re-encoded: metadata removal is half of what normalising is for.
	clean bool
	size  int64
	sha   string // hex SHA-256 of the whole object
}

// inspect reads r to the end, hashing and counting it as it goes. It buffers
// nothing beyond a small window, so cost is I/O only.
func inspect(r io.Reader) (shape, error) {
	h := sha256.New()
	var n int64
	cr := io.TeeReader(r, io.MultiWriter(h, countWriter{&n}))
	br := bufio.NewReaderSize(cr, 32<<10)
	s := shape{format: "other"}
	head, _ := br.Peek(8)
	var err error
	switch {
	case len(head) >= 3 && head[0] == 0xFF && head[1] == 0xD8 && head[2] == 0xFF:
		err = scanJPEG(br, &s)
	case len(head) == 8 && string(head) == "\x89PNG\r\n\x1a\n":
		err = scanPNG(br, &s)
	}
	if err != nil {
		// A truncated or malformed container is simply not clean; the decoder
		// decides later whether it is usable at all. Only I/O failures matter.
		s.clean = false
		if err != errMalformed && err != io.ErrUnexpectedEOF && err != io.EOF {
			return shape{}, err
		}
	}
	// Anything after the end marker is trailing data, which a clean image
	// cannot have. Draining also completes size and hash.
	if rest, derr := io.Copy(io.Discard, br); derr != nil {
		return shape{}, derr
	} else if rest > 0 {
		s.clean = false
	}
	s.size, s.sha = n, hex.EncodeToString(h.Sum(nil))
	return s, nil
}

type countWriter struct{ n *int64 }

func (c countWriter) Write(p []byte) (int, error) { *c.n += int64(len(p)); return len(p), nil }

var errMalformed = io.ErrUnexpectedEOF

func scanJPEG(br *bufio.Reader, s *shape) error {
	s.format = "jpeg"
	if _, err := br.Discard(2); err != nil { // SOI
		return err
	}
	clean := true
	next := byte(0) // a marker already consumed by the entropy scan
	for {
		m := next
		next = 0
		if m == 0 {
			b, err := br.ReadByte()
			if err != nil {
				return err
			}
			if b != 0xFF {
				return errMalformed
			}
			for b == 0xFF { // fill bytes
				if b, err = br.ReadByte(); err != nil {
					return err
				}
			}
			m = b
		}
		switch {
		case m == 0xD9: // EOI
			s.clean = clean && s.w > 0
			return nil
		case m == 0x01 || (m >= 0xD0 && m <= 0xD7):
			continue // standalone markers carry no length
		}
		var l [2]byte
		if _, err := io.ReadFull(br, l[:]); err != nil {
			return err
		}
		n := int(binary.BigEndian.Uint16(l[:])) - 2
		if n < 0 {
			return errMalformed
		}
		if m >= 0xE0 && m <= 0xEF || m == 0xFE { // APPn, COM: metadata
			clean = false
		}
		isSOF := m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC
		if isSOF && n >= 6 {
			var f [6]byte
			if _, err := io.ReadFull(br, f[:]); err != nil {
				return err
			}
			s.h, s.w = int(binary.BigEndian.Uint16(f[1:3])), int(binary.BigEndian.Uint16(f[3:5]))
			n -= 6
		}
		if _, err := br.Discard(n); err != nil {
			return err
		}
		if m != 0xDA { // not SOS
			continue
		}
		// Entropy-coded data: 0xFF is always stuffed (FF00) or a restart marker
		// inside it, so the first other FFxx is the next real marker.
		for {
			b, err := br.ReadByte()
			if err != nil {
				return err
			}
			if b != 0xFF {
				continue
			}
			c, err := br.ReadByte()
			if err != nil {
				return err
			}
			for c == 0xFF {
				if c, err = br.ReadByte(); err != nil {
					return err
				}
			}
			if c == 0x00 || (c >= 0xD0 && c <= 0xD7) {
				continue
			}
			next = c
			break
		}
	}
}

func scanPNG(br *bufio.Reader, s *shape) error {
	s.format = "png"
	if _, err := br.Discard(8); err != nil {
		return err
	}
	clean := true
	for first := true; ; first = false {
		var hd [8]byte
		if _, err := io.ReadFull(br, hd[:]); err != nil {
			return err
		}
		n, typ := int64(binary.BigEndian.Uint32(hd[:4])), string(hd[4:])
		if first {
			if typ != "IHDR" || n < 8 {
				return errMalformed
			}
			var d [8]byte
			if _, err := io.ReadFull(br, d[:]); err != nil {
				return err
			}
			s.w, s.h = int(binary.BigEndian.Uint32(d[:4])), int(binary.BigEndian.Uint32(d[4:]))
			n -= 8
		}
		switch typ {
		case "IHDR", "PLTE", "tRNS", "IDAT", "IEND":
		default:
			clean = false // eXIf, tEXt, iCCP, ...: anything ancillary
		}
		if _, err := io.CopyN(io.Discard, br, n+4); err != nil { // data + CRC
			return err
		}
		if typ == "IEND" {
			s.clean = clean
			return nil
		}
	}
}
