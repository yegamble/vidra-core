package imagenorm

import (
	"encoding/binary"
	"testing"
)

// FuzzExifOrientation only has to not panic and keep orientation in 1..8.
func FuzzExifOrientation(f *testing.F) {
	be := exifSegment(6, binary.BigEndian)
	le := exifSegment(8, binary.LittleEndian)
	f.Add(append([]byte{0xFF, 0xD8}, be...))
	f.Add(append([]byte{0xFF, 0xD8}, le...))
	f.Add(append([]byte{0xFF, 0xD8}, be[:len(be)/2]...))
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF, 'E', 'x', 'i', 'f', 0, 0, 'M', 'M'})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if o, _ := exifInfo(b); o < 1 || o > 8 {
			t.Fatalf("orientation %d out of range", o)
		}
	})
}
