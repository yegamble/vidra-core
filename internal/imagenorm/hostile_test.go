package imagenorm

import (
	"bytes"
	"encoding/binary"
)

// manyGroupsWebP builds a small, valid lossless WebP whose coding metadata (not
// its pixel count) is large: a decoder allocates per Huffman group, so the cost
// follows the group count. Generated in code to keep testdata small.

type lw struct {
	buf  []byte
	acc  uint64
	nacc uint
}

func (z *lw) put(v uint32, n uint) { // LSB-first integer
	for i := uint(0); i < n; i++ {
		z.acc |= uint64((v>>i)&1) << z.nacc
		z.nacc++
		if z.nacc == 8 {
			z.buf = append(z.buf, byte(z.acc))
			z.acc, z.nacc = 0, 0
		}
	}
}
func (z *lw) code(c uint32, l uint) { // Huffman code, MSB first
	for i := int(l) - 1; i >= 0; i-- {
		z.put((c>>uint(i))&1, 1)
	}
}
func (z *lw) bytes() []byte {
	for z.nacc != 0 {
		z.put(0, 1)
	}
	return z.buf
}

var clcOrder = []int{17, 18, 0, 1, 2, 3, 4, 5, 16, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

// clc writes the code-length-code header: nCodes and the 3-bit lengths.
func (z *lw) clc(lens map[int]uint32) {
	n := 0
	for i, s := range clcOrder {
		if lens[s] != 0 {
			n = i + 1
		}
	}
	if n < 4 {
		n = 4
	}
	z.put(0, 1) // not simple
	z.put(uint32(n-4), 4)
	for i := 0; i < n; i++ {
		z.put(lens[clcOrder[i]], 3)
	}
}
func (z *lw) maxSym(ms int) { // useLength=1, n field k=4 -> 10 bits
	z.put(1, 1)
	z.put(4, 3)
	z.put(uint32(ms-2), 10)
}
func (z *lw) simple0() { z.put(1, 1); z.put(0, 1); z.put(0, 1); z.put(0, 1) }

func manyGroupsWebP(w, h, groups int) []byte {
	return riffWrap(riffChunk("VP8L", manyGroupsStream(w, h, groups, false)))
}

// manyGroupsStream is the raw bitstream. With lastOnly every tile references the
// highest group, so the other groups are decoded and discarded.
func manyGroupsStream(w, h, groups int, lastOnly bool) []byte {
	var z lw
	z.put(0x2f, 8)
	z.put(uint32(w-1), 14)
	z.put(uint32(h-1), 14)
	z.put(0, 1)
	z.put(0, 3)
	z.put(0, 1) // no transforms
	// top-level decodePix
	ccBits := uint32(0)
	{
		ccBits = 11
		z.put(1, 1)
		z.put(ccBits, 4)
	}
	z.put(1, 1) // useMeta
	z.put(0, 3) // hBits = 2
	tw, th := (w+3)/4, (h+3)/4
	// meta image decodePix(tw, th, non-top)
	z.put(0, 1) // no cache
	// group 0 of meta: green 256 symbols len 8; codes via CLC {8:1,16:1} -> 8=0,16=1
	z.clc(map[int]uint32{8: 1, 16: 1})
	z.maxSym(44)
	z.code(0, 1) // "8"
	for i := 0; i < 42; i++ {
		z.code(1, 1)
		z.put(3, 2)
	}
	z.code(1, 1)
	z.put(0, 2)
	// red: 16 symbols len 4; CLC {4:1,16:1} -> 4=0,16=1
	z.clc(map[int]uint32{4: 1, 16: 1})
	z.maxSym(4)
	z.code(0, 1)
	z.code(1, 1)
	z.put(3, 2)
	z.code(1, 1)
	z.put(3, 2)
	z.code(1, 1)
	z.put(0, 2)
	z.simple0()
	z.simple0()
	z.simple0()
	for p := 0; p < tw*th; p++ {
		g := p % groups
		if lastOnly {
			g = groups - 1
		}
		z.code(uint32(g&0xFF), 8)
		z.code(uint32(g>>8), 4)
	}
	// the groups
	for g := 0; g < groups; g++ {
		{
			// 1768 x len11, 560 x len12; CLC {16:1, 11:2, 12:2} -> 16=0, 11=10, 12=11
			z.clc(map[int]uint32{16: 1, 11: 2, 12: 2})
			z.maxSym(391)
			z.code(2, 2)
			for i := 0; i < 294; i++ {
				z.code(0, 1)
				z.put(3, 2)
			}
			z.code(0, 1)
			z.put(0, 2)
			z.code(3, 2)
			for i := 0; i < 93; i++ {
				z.code(0, 1)
				z.put(3, 2)
			}
			z.code(3, 2)
		}
		z.simple0()
		z.simple0()
		z.simple0()
		z.simple0()
	}
	// main pixels
	for p := 0; p < w*h; p++ {
		z.code(0, 11)
	}
	return z.bytes()
}

// lateAdobe drops any leading APP0 and puts an Adobe APP14 (transform 0) right
// before EOI, i.e. after the first scan.
func lateAdobe(b []byte) []byte {
	out := append([]byte{}, b[:2]...)
	p := 2
	if b[p] == 0xFF && b[p+1] == 0xE0 {
		p += 2 + int(binary.BigEndian.Uint16(b[p+2:]))
	}
	out = append(out, b[p:len(b)-2]...)
	out = append(out, jpegSegment(0xEE, append([]byte("Adobe"), 0, 100, 0, 0, 0, 0, 0))...)
	return append(out, 0xFF, 0xD9)
}

// repeatScan appends a second copy of the first scan before EOI.
func repeatScan(b []byte) []byte {
	i := bytes.Index(b, []byte{0xFF, 0xDA})
	out := append([]byte{}, b[:len(b)-2]...)
	out = append(out, b[i:len(b)-2]...)
	return append(out, 0xFF, 0xD9)
}
