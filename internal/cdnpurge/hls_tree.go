package cdnpurge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// THE HLS TREE'S PURGE SET, built once.
//
// A ladder's segments have no database rows, so the only way to NAME the URLs an
// edge could hold for them is to LIST the storage tree and map each key back to
// the route it is served at. That used to live in internal/httpapi (the request
// path's snapshot) and the PeerTube importer, which has no httpapi.Server, could
// not reach it — so a re-sync that withdrew a video reported its set as short.
// It lives here, next to VideoPaths, taking the lister as an interface, so every
// caller — the request path and the importer alike — expands a tree through one
// function and a drift between two copies is impossible.

// MaxVideoPurgePaths bounds one video's fan-out.
//
// A long video's ladder is thousands of segments, and each purge is a
// third-party HTTP call: unbounded, that is a background task that runs for
// hours and a purge API that starts rate-limiting the ones that matter. The cap
// is high enough to cover an ordinary video whole and low enough that the worst
// case stays a bounded background task. It equals maxJobPaths, the queue's own
// per-job bound.
const MaxVideoPurgePaths = 5000

// PathSet collects purge URLs in insertion order, de-duplicated, up to
// MaxVideoPurgePaths.
type PathSet struct {
	seen map[string]struct{}
	out  []string
}

// NewPathSet returns an empty set sized for the recorded paths a caller is about
// to add.
func NewPathSet(sizeHint int) *PathSet {
	return &PathSet{seen: make(map[string]struct{}, sizeHint), out: make([]string, 0, sizeHint)}
}

// Add records one path. It returns false once the cap is reached, which a caller
// must report as an INCOMPLETE set; an empty or repeated path is accepted and
// ignored.
func (p *PathSet) Add(mediaPath string) bool {
	if mediaPath == "" {
		return true
	}
	if _, dup := p.seen[mediaPath]; dup {
		return true
	}
	p.seen[mediaPath] = struct{}{}
	p.out = append(p.out, mediaPath)
	return len(p.out) < MaxVideoPurgePaths
}

// Paths is what was added, in order.
func (p *PathSet) Paths() []string { return p.out }

// HLSTree is a streaming tree whose children have to be enumerated from storage
// before they can be named as URLs.
type HLSTree struct {
	// VideoID is the route's own id — the tree is addressed by video, not by key.
	VideoID uuid.UUID
	// ListPrefix is what the storage backend is asked to enumerate. For a
	// Vidra-laid-out video that is the whole per-video tree, EVERY generation
	// included, so a superseded one can be SEEN even though its URLs can no
	// longer be named (see ServedPrefix).
	ListPrefix string
	// ServedPrefix is the promoted generation's own directory — path.Dir of the
	// master key. Only keys under it are reachable at a URL today, because the
	// route resolves every request through the recorded master key.
	ServedPrefix string
	// MasterKey is the promoted playlist's master key. ListKeys answers a prefix
	// that does not exist — or one in a DIFFERENT store than the API serves from —
	// with no keys and no error, so an empty listing proves nothing. The
	// master is the one object a ladder always has; AddHLSTreePaths requires to
	// SEE it before it will call a tree enumerated.
	MasterKey string
	// Version is the ?v= generation tag the promoted tree's children are
	// requested with, and therefore cached under.
	Version string
	// PeerTube marks an imported tree served through the compatibility
	// pseudo-rendition (/hls/peertube/<basename>).
	PeerTube bool
}

// HLSTreeFor describes the streaming tree the edge could be holding children of,
// from the video's promoted playlist row. false when there is no ladder to have
// served: no master key, or one with no directory to list.
//
// The web-video progressive MP4s (web-videos/<id>[/rN]/<rung>.mp4) have no
// entry here and need none: no media route serves them, so they can never have
// reached an edge.
func HLSTreeFor(videoID uuid.UUID, sp sqlcgen.StreamingPlaylist) (HLSTree, bool) {
	if sp.MasterKey == "" || !strings.Contains(sp.MasterKey, "/") {
		return HLSTree{}, false
	}
	served := path.Dir(sp.MasterKey)
	if served == "." {
		return HLSTree{}, false
	}
	tree := HLSTree{
		VideoID:      videoID,
		ListPrefix:   media.HLSKeyPrefix(videoID),
		ServedPrefix: served,
		MasterKey:    sp.MasterKey,
		Version:      HLSCacheVersion(sp),
	}
	// A PeerTube-imported ladder does NOT live under this video's id — it keeps
	// the source instance's layout (streaming-playlists/hls/<source-uuid>/) and
	// is served through the compatibility pseudo-rendition, so the tree to list
	// is the master's own directory and there is no generation beneath it.
	if mediaroute.IsPeerTubeHLSMasterKey(sp.MasterKey) {
		tree.ListPrefix = served
		tree.PeerTube = true
	}
	return tree, true
}

// HLSCacheVersion identifies one persisted HLS generation: the ?v= tag its
// children are requested and cached under. UpdatedAt changes on every playlist
// upsert; the hash fallback keeps hand-built/import fixtures and legacy zero
// timestamps deterministic without exposing a storage key.
func HLSCacheVersion(sp sqlcgen.StreamingPlaylist) string {
	if !sp.UpdatedAt.IsZero() {
		return strconv.FormatInt(sp.UpdatedAt.UnixNano(), 36)
	}
	sum := sha256.Sum256([]byte(sp.MasterKey))
	return hex.EncodeToString(sum[:8])
}

// AddHLSTreePaths lists one tree through lister and hands the URL of every key
// the edge can be holding to add, in listing order. It returns complete=false —
// and ONLY then — when the set it produced is knowably short of what the edge
// could hold. Never report success past one of these:
//
//   - there is no lister, or the listing failed (an unlistable tree has not
//     been enumerated, whatever the error was);
//   - the promoted master key is not in the listing: the listing came from a
//     store (or prefix) that does not hold this ladder, so it enumerated
//     nothing, however many keys or none it returned;
//   - add refused a path because the cap was hit;
//   - A SUPERSEDED GENERATION IS STILL IN THE STORE. Its children were served
//     at the same paths as today's under a DIFFERENT ?v= tag, and that tag is
//     the promoted playlist's own updated-at — it is not recorded anywhere once
//     the row moves on, so those URLs cannot be named. They stop existing when
//     mediagc collects the generation, which is why generation-addressed output
//     makes this bound shrink rather than grow.
//
// NOT ENUMERATED, ON PURPOSE: the byte-slice URLs of an imported rendition
// (?br=, hls_slice.go). One video's run to thousands, which is this fan-out's
// whole budget, so they are bounded by lifetime rather than eviction — the
// edge holds one for five revalidated minutes (delivery.Request.Unpurgeable)
// and is refused when it revalidates.
func AddHLSTreePaths(ctx context.Context, lister storage.ObjectLister, tree HLSTree, add func(string) bool) (complete bool) {
	if lister == nil {
		return false
	}
	listed, err := lister.ListKeys(ctx, tree.ListPrefix)
	if err != nil {
		return false
	}
	complete = true
	sawMaster := false
	servedPrefix := strings.TrimSuffix(tree.ServedPrefix, "/") + "/"
	for _, key := range listed {
		if key == tree.MasterKey {
			sawMaster = true
		}
		if !strings.HasPrefix(key, servedPrefix) {
			// A key outside the promoted generation's own directory —
			// which is what a SUPERSEDED generation looks like when the
			// promoted one is streaming-playlists/<id>/rN.
			complete = false
			continue
		}
		rel, mapped := hlsTreeRelForKey(tree.ServedPrefix, key, tree.PeerTube)
		if !mapped {
			// The OTHER shape a superseded generation takes, and it is the
			// one a prefix test cannot see: when the promoted generation is
			// the legacy in-place layout (generation 0), every later
			// generation sits UNDER it at streaming-playlists/<id>/rN/…, so
			// it passes the prefix check above and only the route grammar
			// rejects it. Without this branch a video that had been
			// re-transcoded once would report a complete purge while its
			// previous generation stayed at the edge.
			if !tree.PeerTube && supersededGenerationKey(servedPrefix, key) {
				complete = false
			}
			// Otherwise: a playlist, a manifest or a download derivative —
			// named by another route or never at the edge at all.
			continue
		}
		if !add(mediaroute.HLSChild(tree.VideoID, rel, tree.Version)) {
			return false
		}
	}
	return complete && sawMaster
}

// supersededGenerationKey reports that a key under the promoted generation's own
// prefix in fact belongs to a LATER generation directory
// (streaming-playlists/<id>/rN/…). It is only ever true when the promoted
// generation is the legacy in-place layout, because that layout is the parent of
// every rN directory the video has ever had.
func supersededGenerationKey(servedPrefix, key string) bool {
	rest, ok := strings.CutPrefix(key, servedPrefix)
	if !ok {
		return false
	}
	seg, _, found := strings.Cut(rest, "/")
	return found && media.IsHLSGenerationName(seg)
}

// hlsTreeRelForKey maps a storage key under a video's streaming prefix back to
// the "<rendition>/<file>" the HLS route serves it at. ok=false means the edge
// cannot be holding this object at all.
//
// It is deliberately the ROUTE's own admission test (mediaroute.HLSChildShape,
// the same shapes handleGetHLSFile enforces) rather than a looser "anything
// under the prefix": the route answers 404 for every name outside those
// patterns, so a purge for one would name a URL that has never existed. Two
// further exclusions, both correctness rather than tidiness:
//
//   - PLAYLISTS AND MANIFESTS ARE NOT AT THE EDGE. delivery.Redirectable is
//     false for an m3u8 and serveCMAFManifest keeps the .mpd on the origin, so
//     no edge URL for one is ever minted.
//   - THE DOWNLOAD DERIVATIVES ARE NOT HERE. A rendition's progressive MP4 and
//     the audio.m4a live INSIDE the ladder's directory but are served by the
//     /download routes, so they are named by mediaroute.RenditionDownload and
//     mediaroute.Video instead — at the URL the edge actually holds them under.
func hlsTreeRelForKey(prefix, key string, peertube bool) (string, bool) {
	rel, ok := strings.CutPrefix(key, strings.TrimSuffix(prefix, "/")+"/")
	if !ok || rel == "" {
		return "", false
	}
	if peertube {
		if strings.Contains(rel, "/") || !mediaroute.HLSPeerTubeFileName.MatchString(rel) || !redirectableHLSChild(rel) {
			return "", false
		}
		return mediaroute.HLSPeerTubeRendition + "/" + rel, true
	}
	rendition, file, found := strings.Cut(rel, "/")
	if !found || strings.Contains(file, "/") {
		return "", false
	}
	canonical, cmaf, _ := mediaroute.HLSChildShape(rendition, file)
	if (!canonical && !cmaf) || !redirectableHLSChild(file) {
		return "", false
	}
	return rel, true
}

// redirectableHLSChild reports whether a file under the streaming tree is one
// the delivery resolver may redirect — opaque media bytes, not a manifest.
func redirectableHLSChild(file string) bool {
	switch path.Ext(file) {
	case ".m3u8", ".mpd":
		return false
	default:
		return true
	}
}

// VideoTreeFacts is VideoFacts plus the one read that names a video's ladder.
// *sqlcgen.Queries satisfies it.
type VideoTreeFacts interface {
	VideoFacts
	GetStreamingPlaylist(ctx context.Context, videoID uuid.UUID) (sqlcgen.StreamingPlaylist, error)
}

// VideoPathsWithTree is VideoPaths for a caller that CAN list the video's
// storage — the PeerTube importer's re-sync, which holds its destination media
// store. It names everything VideoPaths names and then the ladder's children,
// through AddHLSTreePaths, the same expansion the request path uses.
//
// complete is true only when the tree really was enumerated (or there is no
// ladder to enumerate). A nil lister, a failed listing, a failed playlist read,
// the cap and a superseded generation all report complete=false, so a purge
// built here can never claim a finished takedown it did not make. An error is
// returned only for the reads VideoPaths itself makes, with the same meaning:
// no paths.
func VideoPathsWithTree(ctx context.Context, q VideoTreeFacts, lister storage.ObjectLister, videoID uuid.UUID) (paths []string, complete bool, err error) {
	recorded, complete, err := VideoPaths(ctx, q, videoID)
	if err != nil || complete {
		return recorded, complete, err
	}
	// VideoPaths is incomplete only because the video has a ladder whose
	// children it cannot name.
	set := NewPathSet(len(recorded))
	for _, p := range recorded {
		if !set.Add(p) {
			return set.Paths(), false, nil
		}
	}
	sp, perr := q.GetStreamingPlaylist(ctx, videoID)
	if errors.Is(perr, pgx.ErrNoRows) {
		// The ladder went between the two reads: nothing is left to have served.
		return set.Paths(), true, nil
	}
	if perr != nil {
		return set.Paths(), false, nil
	}
	tree, ok := HLSTreeFor(videoID, sp)
	if !ok {
		return set.Paths(), true, nil
	}
	complete = AddHLSTreePaths(ctx, lister, tree, set.Add)
	return set.Paths(), complete, nil
}
