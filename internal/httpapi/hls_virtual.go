package httpapi

import (
	"regexp"
	"strconv"
	"strings"
)

const hlsByteRangeTag = "#EXT-X-BYTERANGE:"

var (
	hlsMapTagRE       = regexp.MustCompile(`^#EXT-X-MAP:`)
	hlsMapByteRangeRE = regexp.MustCompile(`,?BYTERANGE="([^"]*)"`)
)

// virtualizeByteRanges turns a playlist that addresses segments as byte ranges
// of one file into one that addresses each as a URL of its own:
//
//	#EXT-X-BYTERANGE:4@5          →   file.mp4?br=5_4
//	file.mp4
//
// which is what lets a cache hold a segment instead of facing the whole
// rendition (see hlsByteSliceParam). Nothing in the store changes; the same
// bytes are reached through handleGetHLSFile's slice path.
//
// ALL OR NOTHING. A playlist that cannot be converted whole — a range over
// maxHLSByteSlice, one this cannot parse, a URI that is absolute or already
// carries a query, a mix of ranged and whole segments — is returned exactly as
// stored. Its byte ranges still play, and a half-converted playlist would be a
// new failure in exchange for a slower success.
func virtualizeByteRanges(playlist []byte) []byte {
	lines := strings.Split(string(playlist), "\n")
	out := make([]string, 0, len(lines))
	var (
		pending          string // the EXT-X-BYTERANGE value awaiting its URI
		prevURI          string
		prevEnd          int64
		converted, whole bool
	)
	for _, line := range lines {
		text := strings.TrimSuffix(line, "\r")
		eol := line[len(text):]
		switch {
		case strings.HasPrefix(text, hlsByteRangeTag):
			if pending != "" {
				return playlist
			}
			pending = strings.TrimPrefix(text, hlsByteRangeTag)
			if pending == "" {
				return playlist
			}
			continue // the tag is replaced by the URL of the line it governs
		case hlsMapTagRE.MatchString(text):
			rewritten, ok := virtualizeMapTag(text)
			if !ok {
				return playlist
			}
			converted = converted || rewritten != text
			out = append(out, rewritten+eol)
			continue
		case text == "" || strings.HasPrefix(text, "#"):
			out = append(out, line)
			continue
		}
		if pending == "" {
			whole = true
			out = append(out, line)
			continue
		}
		length, offset, hasOffset := strings.Cut(pending, "@")
		if !hasOffset {
			// RFC 8216 §4.3.2.2: the range starts where the previous range of
			// the SAME resource ended.
			if prevURI != text || !allDigits(length) {
				return playlist
			}
			offset = strconv.FormatInt(prevEnd, 10)
		}
		slice, ok := parseHLSByteSlice(offset + "_" + length)
		if !ok || !sliceableURI(text) {
			return playlist
		}
		out = append(out, text+"?"+hlsByteSliceParam+"="+offset+"_"+length+eol)
		prevURI, prevEnd, pending, converted = text, slice.offset+slice.length, "", true
	}
	if pending != "" || !converted || whole {
		return playlist
	}
	return []byte(strings.Join(out, "\n"))
}

// virtualizeMapTag moves an EXT-X-MAP's BYTERANGE into its URI. A map with no
// BYTERANGE is a file of its own and is left alone. Unlike a segment's, a
// map's range has nothing to continue from, so its offset is required.
func virtualizeMapTag(line string) (string, bool) {
	m := hlsMapByteRangeRE.FindStringSubmatch(line)
	if m == nil {
		return line, true
	}
	length, offset, hasOffset := strings.Cut(m[1], "@")
	uri := hlsPlaylistURIAttrRE.FindStringSubmatch(line)
	if !hasOffset || uri == nil || !sliceableURI(uri[1]) {
		return line, false
	}
	if _, ok := parseHLSByteSlice(offset + "_" + length); !ok {
		return line, false
	}
	line = hlsMapByteRangeRE.ReplaceAllString(line, "")
	return strings.Replace(line, uri[0], `URI="`+uri[1]+"?"+hlsByteSliceParam+"="+offset+"_"+length+`"`, 1), true
}

// sliceableURI reports a reference this api serves itself and can append a
// query to: relative, with no query or fragment of its own.
func sliceableURI(raw string) bool {
	return isRelativePlaylistURI(raw) && !strings.ContainsAny(raw, "?#")
}
