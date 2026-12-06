// Package tree builds the list of objects the enroller adds to the reference
// IPFS node for one video's promoted HLS generation (build plan C7b).
//
// Whatever this list names becomes anonymously fetchable by content id, so it
// is exactly the files the HLS routes serve, decided by the one shared
// definition (mediaroute.HLSServedRel, which the copy-mirror also pins by), and
// never a progressive or audio-only download that happens to sit in the same
// directory.
//
// Build is pure: it reads no storage and computes no hash. The object id
// commits to each object's sha256, and a multipart part's Abspath header is
// sent before its body, so the digest cannot be taken while the object streams
// to the node. It must already be on record; a listed file without one refuses
// the tree (ErrNoRecordedHash) rather than being read twice.
//
// It does not parse playlists: membership is the shared path definition, and
// completeness is a shape check (a master, a media playlist, a payload).
//
// The package must not import the Kubo client: only internal/ipfsreference/enroll
// may (see kubo/boundary_test.go). Its output maps field for field onto
// InsertReferenceObject and onto the client's Part.
package tree

import (
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
)

// TinyMaxBytes is the size at or under which an object is added by copy rather
// than by reference (spec §6.2 placeholder). Playlists and init segments are
// that small and are the files most likely to be byte-identical across videos;
// copying them keeps one video's withdrawal from removing a block another
// video's tree still references by URL.
const TinyMaxBytes = 32 << 10

var (
	// ErrInvalidGeneration means the video id or master key is malformed, or a
	// native master is not under this video's own HLS directory.
	ErrInvalidGeneration = errors.New("tree: generation is not this video's")
	// ErrUnsafePath means a listed key is outside the generation or has a path
	// element that could escape or alias inside the wrapped directory.
	ErrUnsafePath = errors.New("tree: object path could escape the tree")
	// ErrCollision means two listed objects would land at one path.
	ErrCollision = errors.New("tree: two objects at one path")
	// ErrIncomplete means the generation cannot play: no master, no media
	// playlist, no media payload, or an empty object.
	ErrIncomplete = errors.New("tree: generation is empty or incomplete")
	// ErrNoRecordedHash means a playback file has no recorded sha256.
	ErrNoRecordedHash = errors.New("tree: playback file has no recorded sha256")

	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Stored is one object listed under the generation's directory, with the
// sha256 the caller has on record for it ("" when it has none).
type Stored struct {
	Key    string
	Size   int64
	SHA256 string
}

// Object is one file of the playback tree, in add order.
type Object struct {
	RelPath   string // path inside the wrapped directory, the part's name
	ObjectKey string // storage key the origin serves
	Size      int64
	SHA256    string
	OID       string // ipfsreference.OID of this object
	OriginURL string // the part's Abspath
	Tiny      bool   // add by copy, not by reference
}

// Build returns the playback objects of the generation whose master is
// masterKey, sorted by RelPath in byte order: the root CID depends on add
// order, so the same generation must always yield the same list.
func Build(videoID, masterKey string, listing []Stored) ([]Object, error) {
	prefix, err := generationPrefix(videoID, masterKey)
	if err != nil {
		return nil, err
	}
	imported := mediaroute.IsPeerTubeHLSMasterKey(masterKey)
	seen := make(map[string]bool, len(listing))
	var objs []Object
	for _, s := range listing {
		rel, ok := strings.CutPrefix(s.Key, prefix)
		if !ok || !safePath(rel) {
			return nil, ErrUnsafePath
		}
		if seen[rel] {
			return nil, ErrCollision
		}
		seen[rel] = true
		if !mediaroute.HLSServedRel(rel, masterKey, imported) {
			continue
		}
		if s.Size <= 0 {
			return nil, ErrIncomplete
		}
		if !sha256Hex.MatchString(s.SHA256) {
			return nil, ErrNoRecordedHash
		}
		oid, err := ipfsreference.OID(videoID, masterKey, rel, s.Size, s.SHA256)
		if err != nil {
			return nil, ErrUnsafePath
		}
		origin, err := ipfsreference.OriginURL(videoID, oid)
		if err != nil {
			return nil, ErrInvalidGeneration
		}
		objs = append(objs, Object{
			RelPath: rel, ObjectKey: s.Key, Size: s.Size, SHA256: s.SHA256,
			OID: oid, OriginURL: origin, Tiny: s.Size <= TinyMaxBytes,
		})
	}
	if !playable(objs, path.Base(masterKey)) {
		return nil, ErrIncomplete
	}
	slices.SortFunc(objs, func(a, b Object) int { return strings.Compare(a.RelPath, b.RelPath) })
	return objs, nil
}

// generationPrefix is the directory holding masterKey. A native master must
// sit under this video's HLS directory. An imported tree keeps the source
// instance's own directory id, which cannot be tied to videoID here; the
// caller's master key comes from this video's playlist record.
func generationPrefix(videoID, masterKey string) (string, error) {
	id, err := uuid.Parse(videoID)
	if err != nil || id.String() != videoID || !safePath(masterKey) || !strings.Contains(masterKey, "/") {
		return "", ErrInvalidGeneration
	}
	prefix := path.Dir(masterKey) + "/"
	if !mediaroute.IsPeerTubeHLSMasterKey(masterKey) && !strings.HasPrefix(prefix, media.HLSKeyPrefix(id)+"/") {
		return "", ErrInvalidGeneration
	}
	return prefix, nil
}

// safePath refuses an empty path and any empty, "." or ".." element, so no
// listed key can name a file outside the wrapped directory or alias another.
func safePath(p string) bool {
	if p == "" {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// playable is the completeness shape: the master, at least one other
// playlist, and at least one media payload.
func playable(objs []Object, master string) bool {
	var hasMaster, hasPlaylist, hasPayload bool
	for _, o := range objs {
		switch {
		case o.RelPath == master:
			hasMaster = true
		case path.Ext(o.RelPath) == ".m3u8":
			hasPlaylist = true
		case path.Ext(o.RelPath) != ".mpd":
			hasPayload = true
		}
	}
	return hasMaster && hasPlaylist && hasPayload
}
