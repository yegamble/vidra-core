package httpapi

import (
	"errors"
	"io"
	"strconv"
	"strings"
)

// hlsByteSliceParam names a byte range of a single-file rendition that is to be
// answered as a complete object: ?br=<offset>_<length>. It is served only with
// the signature the playlist minted for that exact range (hlsSliceSigParam).
//
// An imported rendition is ONE fragmented MP4, and its playlist addresses the
// segments inside it with EXT-X-BYTERANGE. The player only ever asks for a few
// megabytes, but everything between it and the store sees a single object of
// up to several gigabytes: a CDN edge either refuses to store it or pulls the
// whole file through the origin to answer the first range. Naming the range in
// the URL instead makes each segment its own small, separately cacheable
// object without rewriting a byte in the store.
const hlsByteSliceParam = "br"

// maxHLSByteSlice bounds one slice. A segment is a few seconds of one
// rendition — tens of megabytes at the extreme — so anything larger is not a
// segment, and an unbounded slice would just be the whole-file request this
// parameter exists to replace. A playlist with a larger range is simply left
// unconverted, and its byte ranges still play.
const maxHLSByteSlice = 64 << 20

// objectSlice is a contiguous byte range of a stored object.
type objectSlice struct {
	offset, length int64
}

// parseHLSByteSlice reads "<offset>_<length>": plain decimal digits only, a
// positive length within maxHLSByteSlice, and an end that does not overflow.
// One spelling per range, because the value is part of a cache key.
func parseHLSByteSlice(raw string) (objectSlice, bool) {
	off, length, ok := strings.Cut(raw, "_")
	if !ok || !allDigits(off) || !allDigits(length) {
		return objectSlice{}, false
	}
	o, err := strconv.ParseInt(off, 10, 64)
	if err != nil {
		return objectSlice{}, false
	}
	n, err := strconv.ParseInt(length, 10, 64)
	if err != nil || n <= 0 || n > maxHLSByteSlice || o > (1<<63-1)-n {
		return objectSlice{}, false
	}
	return objectSlice{offset: o, length: n}, true
}

func allDigits(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// errSliceOutOfRange reports a slice that is not wholly inside its object.
var errSliceOutOfRange = errors.New("httpapi: byte slice is outside the stored object")

// sliceReadSeeker presents [offset, offset+length) of rs as a complete stream,
// so http.ServeContent's Range and conditional handling address the slice
// rather than the object behind it. io.SectionReader would do, but it needs an
// io.ReaderAt and the store only promises Read and Seek.
type sliceReadSeeker struct {
	rs   io.ReadSeeker
	s    objectSlice
	pos  int64
	sync bool // rs is positioned at s.offset+pos
}

// newSliceReadSeeker fails with errSliceOutOfRange unless the slice lies
// inside rs: a short answer under a 200 would be cached as the segment.
func newSliceReadSeeker(rs io.ReadSeeker, s objectSlice) (*sliceReadSeeker, error) {
	size, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	if s.offset+s.length > size {
		return nil, errSliceOutOfRange
	}
	return &sliceReadSeeker{rs: rs, s: s}, nil
}

func (r *sliceReadSeeker) Read(p []byte) (int, error) {
	remaining := r.s.length - r.pos
	if remaining <= 0 {
		return 0, io.EOF
	}
	if !r.sync {
		if _, err := r.rs.Seek(r.s.offset+r.pos, io.SeekStart); err != nil {
			return 0, err
		}
		r.sync = true
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := r.rs.Read(p)
	r.pos += int64(n)
	if err == io.EOF && r.pos < r.s.length {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (r *sliceReadSeeker) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.pos
	case io.SeekEnd:
		offset += r.s.length
	}
	if offset < 0 {
		return 0, errors.New("httpapi: negative slice position")
	}
	r.pos, r.sync = offset, false
	return offset, nil
}
