// Package ipfsreference holds the parameters frozen for the reference IPFS
// node (spec 2026-09-20-ipfs-reference-pinning-design.md §0.5).
//
// Changing any value here after the first catalogue enrolment changes the root
// CID of every video for the same bytes, so the whole catalogue would have to be
// re-read from the bucket and re-added. They live in exactly one place so that
// every component imports them instead of keeping a copy.
//
// The origin URL form matters as much as the add parameters: Kubo records the
// URL of every nocopy leaf, so moving the origin or reshaping its route also
// means re-adding every video.
//
// The oid derivation (OID) is NOT frozen in that sense. The enroller computes
// an oid once and records it in the ledger; the origin looks the oid up there
// and never recomputes it, so a changed derivation affects only enrolments
// made after the change. It changed once already: the content hash was dropped
// from it (see OID).
package ipfsreference

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

const (
	// ChunkSize is the fixed-size chunker's block size: 1 MiB.
	ChunkSize = 1 << 20
	// Chunker is ChunkSize in Kubo's chunker syntax.
	Chunker = "size-1048576"
	// CIDVersion is the CID version of every block and root.
	CIDVersion = 1
	// RawLeaves stores file data as raw (codec 0x55) leaves.
	RawLeaves = true
	// WrapWithDirectory adds a playback tree as one wrapping directory, so a
	// video has a single root.
	WrapWithDirectory = true
)

// AddQuery is the exact /api/v0/add query string of a catalogue enrolment:
// nocopy (the node keeps a URL reference instead of the bytes), no pin (the
// enroller pins only after checking the root), and no progress rows.
func AddQuery() string {
	return "nocopy=true&pin=false&cid-version=" + strconv.Itoa(CIDVersion) +
		"&raw-leaves=" + strconv.FormatBool(RawLeaves) +
		"&chunker=" + Chunker +
		"&wrap-with-directory=" + strconv.FormatBool(WrapWithDirectory) +
		"&progress=false"
}

const (
	// OriginBase is the reference origin as the reference node reaches it: the
	// Compose service name on the profile's internal network. It is part of
	// every recorded leaf URL, so it is a constant, not a setting.
	OriginBase = "http://ipfs-reference-origin:8785"
	// originRoute is the origin's object route, the form the existing
	// per-video tooling already serves: /v1/references/<video>/<oid>.
	originRoute = "/v1/references/"
	// GatewayPathPrefix is the same-origin path namespace viewers read verified
	// blocks under (spec §0.4).
	GatewayPathPrefix = "/ipfs/"
)

var (
	// ErrInvalidReference means an input to OriginURL, CheckOriginURL or OID is
	// outside the frozen form.
	ErrInvalidReference = errors.New("ipfsreference: input outside the frozen form")

	uuidForm = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hexForm  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// keySegment is one element of a storage key or playback path. It admits
	// no NUL (the oid separator), no empty or dot-only element and no escape.
	keySegment = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,254}$`)
)

// OriginURL is the Abspath the enroller records for one object. Both inputs
// are checked against their exact form, so no value can steer the URL off the
// origin route (a "../" in either would otherwise climb out of it).
func OriginURL(videoID, oid string) (string, error) {
	if !uuidForm.MatchString(videoID) || !hexForm.MatchString(oid) {
		return "", ErrInvalidReference
	}
	return OriginBase + originRoute + videoID + "/" + oid, nil
}

// CheckOriginURL refuses any Abspath that is not exactly an OriginURL. Kubo
// fetches a recorded URL on every read of that leaf, so a filesystem path, a
// different host or a URL that a parser could resolve elsewhere must never
// reach it. The check is on the exact string, not a parsed URL, because two
// URL parsers disagreeing is the failure this guards against.
func CheckOriginURL(abspath string) error {
	rest, ok := strings.CutPrefix(abspath, OriginBase)
	if !ok {
		return ErrInvalidReference
	}
	_, _, err := ParseOriginPath(rest)
	return err
}

// ParseOriginPath splits an origin request target, exactly
// /v1/references/<video>/<oid>, into its video id and oid. Anything else (an
// extra segment, a query, a doubled slash, an upper-case id) is refused, so
// the origin and CheckOriginURL accept the same strings and nothing more.
func ParseOriginPath(target string) (videoID, oid string, err error) {
	rest, ok := strings.CutPrefix(target, originRoute)
	if !ok {
		return "", "", ErrInvalidReference
	}
	videoID, oid, ok = strings.Cut(rest, "/")
	if !ok || !uuidForm.MatchString(videoID) || !hexForm.MatchString(oid) {
		return "", "", ErrInvalidReference
	}
	return videoID, oid, nil
}

// OID derives the opaque origin id of one object of a playback tree: the
// SHA-256, in lower-case hex, of
//
//	video_id NUL master_key NUL relative path NUL decimal size
//
// relPath is the object's path inside the wrapped tree. No S3 version id is
// included (owner ruling, 2026-12-05): the id then survives local or
// unversioned storage and a bucket restore, and a changed object is still
// refused because Kubo re-hashes every block it reads.
//
// No content hash is included either (architect ruling, 2026-12-05). Core
// records no sha256 for HLS playlists or segments (migration 0106), a part's
// Abspath header is sent before its body so the hash cannot be taken while the
// object streams to the node, and a separate hashing pass would double
// enrolment egress. Integrity rests where it already did: the node hash-checks
// every block against the CID.
//
// Each field is checked so that no NUL or alternative spelling can make two
// objects share a preimage.
func OID(videoID, masterKey, relPath string, size int64) (string, error) {
	if !uuidForm.MatchString(videoID) || !cleanKey(masterKey) || !cleanKey(relPath) || size < 0 {
		return "", ErrInvalidReference
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		videoID, masterKey, relPath, strconv.FormatInt(size, 10),
	}, "\x00")))
	return hex.EncodeToString(sum[:]), nil
}

func cleanKey(key string) bool {
	if key == "" || len(key) > 1024 {
		return false
	}
	for _, s := range strings.Split(key, "/") {
		if !keySegment.MatchString(s) {
			return false
		}
	}
	return true
}
