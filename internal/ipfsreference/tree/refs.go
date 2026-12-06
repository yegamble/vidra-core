package tree

import (
	"errors"
	"strings"

	"github.com/vidra/vidra-core/internal/hlsmanifest"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
)

var (
	// ErrDanglingReference means a playlist names something that is not an
	// entry of the tree: an absolute, rooted, escaping, escaped or
	// cross-generation URI, a file of the other packaging format, a file the
	// HLS routes do not serve, or a served name the tree does not hold.
	ErrDanglingReference = errors.New("tree: playlist reference does not resolve inside the tree")
	// ErrUnreferenced means an entry of the tree is reached from no playlist.
	ErrUnreferenced = errors.New("tree: entry referenced by no playlist")
	// ErrBadPlaylist means a playlist body is missing, malformed, supplied for
	// a file that is not a playlist of the tree, or part of a reference cycle.
	ErrBadPlaylist = errors.New("tree: playlist missing, malformed or cyclic")
)

// CheckReferences proves that t is exactly what its playlists play: walking
// from the master, every reference resolves to an entry of t, and every entry
// is reached. bodies maps a playlist's RelPath to its stored bytes, which the
// caller reads (playlists are small; segments are never read). Resolution is
// mediaroute.ResolveHLSReference, the resolver blobverify walks with, and the
// parsing is hlsmanifest's.
//
// The stored bytes are what the node serves, unrewritten. An imported master
// whose bytes name its variants by absolute URL plays through the API (which
// rewrites it) but not from the node, so it is refused here, not enrolled.
func CheckReferences(t Tree, bodies map[string][]byte) error {
	gen := t.Generation
	prefix, err := generationPrefix(gen)
	if err != nil {
		return err
	}
	byKey := make(map[string]bool, len(t.Objects))
	for _, o := range t.Objects {
		byKey[o.ObjectKey] = true
	}
	for rel := range bodies {
		if !strings.HasSuffix(rel, ".m3u8") || !byKey[prefix+rel] {
			return ErrBadPlaylist
		}
	}
	cmaf := gen.Format == media.HLSFormatCMAF
	reached := map[string]bool{gen.MasterKey: true}
	active := map[string]bool{}
	var walk func(key string) error
	walk = func(key string) error {
		if active[key] {
			return ErrBadPlaylist
		}
		body, ok := bodies[strings.TrimPrefix(key, prefix)]
		if !ok {
			return ErrBadPlaylist
		}
		active[key] = true
		defer delete(active, key)
		var refErr error
		err := hlsmanifest.VisitReferences(body, func(ref hlsmanifest.Reference) error {
			child, err := mediaroute.ResolveHLSReference(gen.MasterKey, cmaf, key, ref.URI)
			if err != nil || !byKey[child] {
				refErr = ErrDanglingReference
				return refErr
			}
			playlist := strings.HasSuffix(child, ".m3u8")
			if ref.Kind == hlsmanifest.PlaylistReference && !playlist {
				refErr = ErrDanglingReference
				return refErr
			}
			if playlist && (active[child] || !reached[child]) {
				reached[child] = true
				refErr = walk(child)
				return refErr
			}
			reached[child] = true
			return nil
		})
		if refErr != nil {
			return refErr
		}
		if err != nil {
			return ErrBadPlaylist
		}
		return nil
	}
	if err := walk(gen.MasterKey); err != nil {
		return err
	}
	for key := range byKey {
		if !reached[key] {
			return ErrUnreferenced
		}
	}
	return nil
}
