// Package tree builds the list of objects the enroller adds to the reference
// IPFS node for one video's promoted HLS generation (build plan C7b).
//
// Whatever this list names becomes anonymously fetchable by content id, so it
// is exactly the files the HLS routes serve for the generation's recorded
// packaging format, decided by the shared definition
// (mediaroute.HLSServedRelInFormat, which blobverify applies too), and never a
// progressive or audio-only download, nor a stale tree of the other format,
// that happens to sit in the same directory.
//
// Build is pure: it reads no storage and hashes nothing. The object id holds no
// content hash (see ipfsreference.OID); integrity rests on the node
// hash-checking every block against the CID.
//
// Build does not parse playlists: membership is the shared path definition,
// and completeness is a shape check (a master, a media playlist, a payload).
// CheckReferences then proves, from the playlist bodies, that the tree is
// exactly what its playlists reference.
//
// The package must not import the Kubo client: only internal/ipfsreference/enroll
// may (see kubo/boundary_test.go). Its output maps field for field onto
// InsertReferenceObject and onto the client's Part.
package tree

import (
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
)

const (
	// TinyMaxBytes is the size at or under which an object is added by copy
	// rather than by reference (spec §6.2 placeholder). Init segments are that
	// small and are among the files most likely to be byte-identical across
	// videos; copying them keeps one video's withdrawal from removing a block
	// another video's tree still references by URL. Every playlist is copied
	// whatever its size (see Object.Tiny).
	TinyMaxBytes = 32 << 10
	// MaxObjects and MaxBytes bound one tree. They equal the bounds the
	// PeerTube importer puts on one HLS tree (peertubeimport.MaxHLSTreeObjects,
	// MaxHLSTreeBytes; a test pins them equal). A tree above either is not
	// enrolled; it still plays from the origin.
	MaxObjects = 10000
	MaxBytes   = 64 << 30
)

var (
	// ErrInvalidGeneration means the video id, master key or format is
	// malformed, a native master is not under this video's own HLS directory,
	// or an imported master is not streaming-playlists/hls/<dir>/<file>.
	ErrInvalidGeneration = errors.New("tree: generation is not this video's")
	// ErrUnsafePath means a listed key is outside the generation or has a path
	// element that could escape or alias inside the wrapped directory.
	ErrUnsafePath = errors.New("tree: object path could escape the tree")
	// ErrCollision means two listed objects would land at one path.
	ErrCollision = errors.New("tree: two objects at one path")
	// ErrIncomplete means the generation cannot play: no master, no media
	// playlist, no media payload, or an empty object.
	ErrIncomplete = errors.New("tree: generation is empty or incomplete")
	// ErrTooManyObjects means the tree lists more than MaxObjects files.
	ErrTooManyObjects = errors.New("tree: too many objects")
	// ErrTooLarge means the tree's files total more than MaxBytes.
	ErrTooLarge = errors.New("tree: too many bytes")
)

// Generation identifies the served generation exactly as the playback
// session reads it from the video's streaming-playlist row: the promoted
// master key and its recorded packaging format. The ledger keys a pin on
// (video_id, master_key) and the session offers a pin only for the master it
// is serving, so the enroller re-reads the row and compares it with
// Tree.Generation before pinning.
type Generation struct {
	VideoID   string
	MasterKey string
	Format    string // media.HLSFormatTS or media.HLSFormatCMAF
}

// Stored is one object listed under the generation's directory. Size is the
// value the storage listing (or a stat) reported for the object, never a
// database column: the origin serves exactly that many bytes and the oid
// commits to it.
type Stored struct {
	Key  string
	Size int64
}

// Object is one file of the playback tree, in add order.
type Object struct {
	RelPath   string // path inside the wrapped directory, the part's name
	ObjectKey string // storage key the origin serves
	Size      int64
	OID       string // ipfsreference.OID of this object
	OriginURL string // the part's Abspath
	// Tiny means add by copy, not by reference. It is set for every object of
	// at most TinyMaxBytes and for EVERY playlist: with no recorded hash, only
	// the size would tie a by-reference playlist to the bytes CheckReferences
	// read, and a long media playlist is larger than TinyMaxBytes. A copied
	// playlist is the bytes the node holds, so what was checked is what plays.
	Tiny bool
}

// Tree is a built playback tree and the generation it was built for.
type Tree struct {
	Generation Generation
	Objects    []Object // sorted by RelPath in byte order
	Bytes      int64
}

// Build returns the playback objects of gen. They are sorted by RelPath in
// byte order: the root CID depends on add order, so the same generation must
// always yield the same list, whatever order storage listed it in.
func Build(gen Generation, listing []Stored) (Tree, error) {
	prefix, err := generationPrefix(gen)
	if err != nil {
		return Tree{}, err
	}
	imported := mediaroute.IsPeerTubeHLSMasterKey(gen.MasterKey)
	cmaf := gen.Format == media.HLSFormatCMAF
	seen := make(map[string]bool, len(listing))
	t := Tree{Generation: gen}
	for _, s := range listing {
		rel, ok := strings.CutPrefix(s.Key, prefix)
		if !ok || !safePath(rel) {
			return Tree{}, ErrUnsafePath
		}
		if seen[rel] {
			return Tree{}, ErrCollision
		}
		seen[rel] = true
		// The DASH manifest is served by the HLS routes but referenced by no HLS
		// playlist, and the verified player (hls.js) never requests it. Listing
		// it would publish a file nothing plays from the node.
		if !mediaroute.HLSServedRelInFormat(rel, gen.MasterKey, imported, cmaf) || path.Ext(rel) == ".mpd" {
			continue
		}
		if s.Size <= 0 {
			return Tree{}, ErrIncomplete
		}
		if len(t.Objects) == MaxObjects {
			return Tree{}, ErrTooManyObjects
		}
		if s.Size > MaxBytes-t.Bytes {
			return Tree{}, ErrTooLarge
		}
		oid, err := ipfsreference.OID(gen.VideoID, gen.MasterKey, rel, s.Size)
		if err != nil {
			return Tree{}, ErrUnsafePath
		}
		origin, err := ipfsreference.OriginURL(gen.VideoID, oid)
		if err != nil {
			return Tree{}, ErrInvalidGeneration
		}
		t.Bytes += s.Size
		t.Objects = append(t.Objects, Object{
			RelPath: rel, ObjectKey: s.Key, Size: s.Size,
			OID: oid, OriginURL: origin, Tiny: s.Size <= TinyMaxBytes || path.Ext(rel) == ".m3u8",
		})
	}
	if !playable(t.Objects, path.Base(gen.MasterKey)) {
		return Tree{}, ErrIncomplete
	}
	slices.SortFunc(t.Objects, func(a, b Object) int { return strings.Compare(a.RelPath, b.RelPath) })
	return t, nil
}

// Prefix is the directory holding gen's master: the one prefix the enroller
// lists, recursively. It refuses every generation Build refuses as invalid, so
// a malformed master key can never widen the listing (an imported master
// directly under the shared hls/ directory would otherwise list every import).
func Prefix(gen Generation) (string, error) { return generationPrefix(gen) }

// generationPrefix is the directory holding the master. A native master must
// sit under this video's HLS directory. An imported tree keeps the source
// instance's own directory id, which cannot be tied to the video here (the
// caller's master key comes from this video's playlist record), but it must be
// exactly streaming-playlists/hls/<dir>/<file>: a master directly under the
// shared hls/ directory would make every imported tree its "generation".
func generationPrefix(gen Generation) (string, error) {
	id, err := uuid.Parse(gen.VideoID)
	if err != nil || id.String() != gen.VideoID || !safePath(gen.MasterKey) ||
		(gen.Format != media.HLSFormatTS && gen.Format != media.HLSFormatCMAF) {
		return "", ErrInvalidGeneration
	}
	prefix := path.Dir(gen.MasterKey) + "/"
	if mediaroute.IsPeerTubeHLSMasterKey(gen.MasterKey) {
		if strings.Count(gen.MasterKey, "/") != 3 {
			return "", ErrInvalidGeneration
		}
	} else if !strings.HasPrefix(prefix, media.HLSKeyPrefix(id)+"/") {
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
		default:
			hasPayload = true
		}
	}
	return hasMaster && hasPlaylist && hasPayload
}
