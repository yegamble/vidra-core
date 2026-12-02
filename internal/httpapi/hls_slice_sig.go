package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// hlsSliceSigParam carries the signature of a byte-slice URL: ?br=O_L&bs=SIG.
//
// A slice is answered as a complete, edge-cacheable object, so an unsigned br
// would let any caller mint cache entries without limit — every distinct
// offset, length or spelling is a new key and a new origin read. The playlist
// is the only thing that knows which ranges are segments, so it signs the ones
// it declares and nothing else is served.
const hlsSliceSigParam = "bs"

const hlsSliceDomainSeparation = "vidra/hls-slice/v1"

// hlsSliceSigBytes truncates the MAC to 128 bits: a forgery buys one cache
// entry, not an account, and the signature rides on every segment line of a
// playlist that can run to thousands.
const hlsSliceSigBytes = 16

var hlsSliceSigEncoding = base64.RawURLEncoding.Strict()

// hlsSliceSigner signs the slices a playlist declares. The key never leaves
// the type. A nil signer signs and verifies nothing: with no secret, playlists
// are left as byte ranges and no slice is served.
type hlsSliceSigner struct {
	key []byte
}

// newHLSSliceSigner derives the key from the server secret under its own
// label, so a slice signature is independent of every other use of the secret.
func newHLSSliceSigner(secret []byte) *hlsSliceSigner {
	if len(secret) == 0 {
		return nil
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(hlsSliceDomainSeparation))
	return &hlsSliceSigner{key: mac.Sum(nil)}
}

// sign binds a slice to one file of one generation of one video. The strings
// are length-prefixed so the MAC'd bytes have exactly one reading. version is
// inside the MAC so a new generation, whose offsets mean different bytes,
// re-signs.
func (g *hlsSliceSigner) sign(videoID, version, file string, s objectSlice) string {
	if g == nil {
		return ""
	}
	mac := hmac.New(sha256.New, g.key)
	fmt.Fprintf(mac, "%d:%s|%d:%s|%d:%s|%d|%d", len(videoID), videoID, len(version), version, len(file), file, s.offset, s.length)
	return hlsSliceSigEncoding.EncodeToString(mac.Sum(nil)[:hlsSliceSigBytes])
}

// verify accepts only the canonical spelling of the signature: the value is
// part of a cache key, so a second spelling would be a second entry.
func (g *hlsSliceSigner) verify(sig, videoID, version, file string, s objectSlice) bool {
	if g == nil {
		return false
	}
	got, err := hlsSliceSigEncoding.DecodeString(sig)
	if err != nil {
		return false
	}
	want, _ := hlsSliceSigEncoding.DecodeString(g.sign(videoID, version, file, s))
	return hmac.Equal(got, want)
}

// hlsSliceQuery reads br and bs from a RAW query that holds nothing but what
// the playlist rewrite and the edge emit — br, bs, v, pt and the edge-origin
// marker — each at most once. Raw, because an escaped or repeated parameter
// would decode to the same request under a different cache key. v and the
// marker have one legal value each. pt is opaque here and a request carrying
// one is never shared-cached — which is exactly why it may not arrive WITH the
// marker: no redirect sends a credentialed request to the edge, so that pair
// is only ever a caller cycling pt values to make the edge miss, and read the
// origin, once per value.
func hlsSliceQuery(rawQuery, version string) (br, bs string, ok bool) {
	seen := map[string]bool{}
	for _, pair := range strings.Split(rawQuery, "&") {
		name, value, found := strings.Cut(pair, "=")
		if !found || seen[name] {
			return "", "", false
		}
		seen[name] = true
		switch name {
		case hlsByteSliceParam:
			br = value
		case hlsSliceSigParam:
			bs = value
		case hlsVersionParam:
			if value != version {
				return "", "", false
			}
		case delivery.EdgeOriginParam:
			if value != delivery.EdgeOriginValue {
				return "", "", false
			}
		case playbackTokenParam:
		default:
			return "", "", false
		}
	}
	if seen[playbackTokenParam] && seen[delivery.EdgeOriginParam] {
		return "", "", false
	}
	return br, bs, seen[hlsByteSliceParam] && seen[hlsSliceSigParam]
}

// declaredHLSSlice returns the slice a request names, if a playlist of the
// CURRENT generation declared exactly it for this file. Off with the switch:
// HLS_VIRTUAL_SEGMENTS=false emits no slice URL, so none is served either.
func (s *Server) declaredHLSSlice(c *echo.Context, sp sqlcgen.StreamingPlaylist, file string) (objectSlice, bool) {
	if !s.hlsVirtualSegments || s.hlsSlices == nil {
		return objectSlice{}, false
	}
	version := hlsCacheVersion(sp)
	br, bs, ok := hlsSliceQuery(c.Request().URL.RawQuery, version)
	if !ok {
		return objectSlice{}, false
	}
	slice, ok := parseHLSByteSlice(br)
	if !ok || !s.hlsSlices.verify(bs, sp.VideoID.String(), version, file, slice) {
		return objectSlice{}, false
	}
	return slice, true
}
