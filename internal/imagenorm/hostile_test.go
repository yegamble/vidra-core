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

// discardedGroupsStream: one tile references only the last group, so every
// other group is decoded and dropped; each is encoded as compactly as possible.
func discardedGroupsStream(w, h, groups int) []byte {
	var z lw
	z.put(0x2f, 8)
	z.put(uint32(w-1), 14)
	z.put(uint32(h-1), 14)
	z.put(0, 1)
	z.put(0, 3)
	z.put(0, 1) // no transforms
	z.put(1, 1)
	z.put(11, 4)
	z.put(1, 1) // useMeta
	z.put(0, 3) // hBits=2
	tw, th := (w+3)/4, (h+3)/4
	// meta image: no cache; green simple 1 symbol = (g&0xff), red simple 1 symbol = g>>8, blue/alpha/dist simple0
	g := groups - 1
	z.put(0, 1)
	// meta-image group: hPix[p]=R? index = hPix[p]<<8|hPix[p+1] where pix is RGBA bytes => R<<8|G
	simple1 := func(sym uint32) { z.put(1, 1); z.put(0, 1); z.put(1, 1); z.put(sym, 8) }
	simple1(uint32(g & 0xff)) // green
	simple1(uint32(g >> 8))   // red
	z.simple0()
	z.simple0()
	z.simple0()
	_ = tw * th      // pixels cost 0 bits
	zero := func() { // normal code, single CLC symbol 0 (len 1), useLength=0
		z.clc(map[int]uint32{0: 1})
		z.put(0, 1)
	}
	for i := 0; i < groups-1; i++ {
		zero()
		zero()
		zero()
		zero()
		zero()
	}
	// kept group: all simple
	z.simple0()
	z.simple0()
	z.simple0()
	z.simple0()
	z.simple0()
	return z.bytes()
}

// lens writes a normal code-length list with run-length codes.
func (z *lw) lens(ls []uint32) {
	// distinct non-zero lengths + 16
	set := map[uint32]bool{}
	for _, l := range ls {
		set[l] = true
	}
	syms := []int{16}
	for l := range set {
		syms = append(syms, int(l))
	}
	clens := map[int]uint32{}
	codes := map[int][2]uint32{} // code,len
	switch len(syms) {
	case 2:
		clens[syms[0]], clens[syms[1]] = 1, 1
	case 3:
		clens[syms[0]], clens[syms[1]], clens[syms[2]] = 1, 2, 2
	default:
		panic("syms")
	}
	// canonical codes over symbol order 0..18
	next := map[uint32]uint32{}
	bl := map[uint32]int{}
	for _, l := range clens {
		bl[l]++
	}
	code := uint32(0)
	for l := uint32(1); l <= 7; l++ {
		code = (code + uint32(bl[l-1])) << 1
		if l == 1 {
			code = 0
		}
		next[l] = code
	}
	// recompute properly: standard
	code = 0
	bl0 := 0
	for l := uint32(1); l <= 7; l++ {
		code = (code + uint32(bl0)) << 1
		next[l] = code
		bl0 = bl[l]
	}
	for s := 0; s < 19; s++ {
		if l, ok := clens[s]; ok {
			codes[s] = [2]uint32{next[l], l}
			next[l]++
		}
	}
	z.clc(clens)
	z.put(0, 1) // useLength=0
	emit := func(s int) { c := codes[s]; z.code(c[0], uint(c[1])) }
	for i := 0; i < len(ls); {
		emit(int(ls[i]))
		j := i + 1
		for j < len(ls) && ls[j] == ls[i] {
			j++
		}
		run := j - i - 1
		for run >= 3 {
			r := min(run, 6)
			if run-r > 0 && run-r < 3 {
				r = run - 3
				if r < 3 {
					r = run
					if r > 6 {
						r = 6
					}
				}
			}
			emit(16)
			z.put(uint32(r-3), 2)
			run -= r
		}
		for ; run > 0; run-- {
			emit(int(ls[i]))
		}
		i = j
	}
}

// fullGroupsStream: every group kept, all five trees at their full symbol count.
func fullGroupsStream(w, h, groups int) []byte {
	var z lw
	z.put(0x2f, 8)
	z.put(uint32(w-1), 14)
	z.put(uint32(h-1), 14)
	z.put(0, 1)
	z.put(0, 3)
	z.put(0, 1)
	z.put(1, 1)
	z.put(11, 4)
	z.put(1, 1)
	z.put(0, 3)
	tw, th := (w+3)/4, (h+3)/4
	z.put(0, 1)
	z.clc(map[int]uint32{8: 1, 16: 1})
	z.maxSym(44)
	z.code(0, 1)
	for i := 0; i < 42; i++ {
		z.code(1, 1)
		z.put(3, 2)
	}
	z.code(1, 1)
	z.put(0, 2)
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
		z.code(uint32(g&0xFF), 8)
		z.code(uint32(g>>8), 4)
	}
	green := make([]uint32, 256+24+2048)
	for i := range green {
		if i < 1768 {
			green[i] = 11
		} else {
			green[i] = 12
		}
	}
	l8 := make([]uint32, 256)
	for i := range l8 {
		l8[i] = 8
	}
	dist := make([]uint32, 40)
	for i := range dist {
		if i < 24 {
			dist[i] = 5
		} else {
			dist[i] = 6
		}
	}
	for g := 0; g < groups; g++ {
		z.lens(green)
		z.lens(l8)
		z.lens(l8)
		z.lens(l8)
		z.lens(dist)
	}
	for p := 0; p < w*h; p++ {
		z.code(0, 11)
		z.code(0, 8)
		z.code(0, 8)
		z.code(0, 8)
	}
	return z.bytes()
}
