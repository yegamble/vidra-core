package peertubeimport

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/cdnpurge"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// A re-sync changes public media from outside every HTTP handler: it replaces a
// poster or a storyboard in place (entities_videoimages.go), and in
// source-authoritative mode it can take a video private (resync.go). The media
// URLs do not change when that happens, so a shared cache keeps answering with
// what was there before — for as long as its TTL, which for a poster's ?v= URL
// is meant to be long. The request handlers purge for their own writes
// (internal/httpapi/media_purge.go); nothing purged for these.
//
// The discipline is the one that file keeps: read what the edge could be
// holding BEFORE the change, purge AFTER it commits. Every function here is a
// no-op without Options.PurgeEdge, so an install with no CDN pays no reads.

// edgeServable is the delivery resolver's fence, public AND published: anything
// else was never handed to a shared cache and has nothing to invalidate.
//
// Deliberately the WIDE fence — it ignores is_sensitive, blocks and every
// narrower reason a video may no longer be redirected to the edge today. The
// question here is what a cache could ALREADY hold, and a copy cached before a
// sensitivity change is still there after it.
//
// A local copy because the same two-clause predicate is unexported in
// internal/video and internal/httpapi, and neither is importable from here
// without pulling the request layer into the importer.
func edgeServable(privacy, state string) bool {
	return privacy == "public" && state == "published"
}

// replacedImagePaths names the URLs of the poster or storyboard that is about
// to be replaced in place. It must run inside the replacing transaction, before
// the delete: the displaced poster's content hash is its ?v= token, and the
// delete removes the only row that records it.
//
// No row means a first import — nothing was ever served, nothing is purged.
// A read failure is returned rather than swallowed. By then the new object is
// already written over the old key; what the error holds back is the ROW and
// the ledger entry, so the next run redoes the replacement and reads the
// displaced hash again while the row that records it still exists. An image
// can wait a run. (A takedown cannot — see withdrawnVideoPaths.)
func (im *Importer) replacedImagePaths(ctx context.Context, q *sqlcgen.Queries, videoID uuid.UUID, fileKind string) ([]string, error) {
	if im.purgeEdge == nil {
		return nil, nil
	}
	prev, err := q.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: fileKind})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v, err := q.GetVideoByID(ctx, videoID)
	if err != nil {
		return nil, err
	}
	if !edgeServable(v.Privacy, v.State) {
		return nil, nil
	}
	return cdnpurge.ReplacedAssetPaths(videoID, fileKind, mediaroute.ThumbnailVersion(prev.Sha256)), nil
}

// withdrawnVideoPaths names what the edge could hold for a video a re-sync is
// about to move away from public+published; was and now are that fence before
// and after. Anything else returns nothing: a video that was not public had
// nothing cached, and one that stays public keeps its URLs valid.
//
// It never returns an error, because a takedown must not wait on the read that
// names its cached copies — the same flip-and-warn the request path applies. A
// failed read is warned about and answered with the URLs that need no row: the
// bare route of every edge-cacheable kind. Purging one the video never had is
// harmless; what is lost is the poster's ?v= URL and the downloads derived
// from the ladder, which is why the set is reported short.
func (im *Importer) withdrawnVideoPaths(ctx context.Context, facts cdnpurge.VideoFacts, videoID uuid.UUID, was, now bool) ([]string, bool) {
	if im.purgeEdge == nil || !was || now {
		return nil, true
	}
	paths, complete, err := cdnpurge.VideoPaths(ctx, facts, videoID)
	if err == nil {
		return paths, complete
	}
	im.logger.WarnContext(ctx, "peertube import: could not read what the CDN edge holds for a video being withdrawn; applying the change and purging only the URLs that need no row",
		"video_id", videoID, "error", err)
	paths = nil
	for _, kind := range mediaroute.EdgeCacheableVideoFileKinds {
		paths = append(paths, mediaroute.VideoFileKindPaths(videoID, kind, "")...)
	}
	return paths, false
}

// purgeEdgePaths hands a committed change's stale URLs to the purge hook.
func (im *Importer) purgeEdgePaths(ctx context.Context, paths []string, complete bool) {
	if im.purgeEdge != nil && len(paths) > 0 {
		im.purgeEdge(ctx, paths, complete)
	}
}

// purgeWithdrawn purges a withdrawn video's URL set and, when that set is
// knowably short, says so twice: a warning naming the video, and one counted
// line in the report. The hook's complete flag only reaches the retry queue
// when the edge refuses something, so without this a takedown whose stream
// segments stayed cached would read exactly like one that finished.
func (im *Importer) purgeWithdrawn(ctx context.Context, r *Report, videoID uuid.UUID, paths []string, complete bool) {
	if im.purgeEdge == nil || len(paths) == 0 {
		return
	}
	im.purgeEdge(ctx, paths, complete)
	if complete {
		return
	}
	im.logger.WarnContext(ctx, "peertube import: a withdrawn video's stream segments were NOT purged from the CDN edge; this run cannot name them and they stay served until the edge's cache lifetime ends",
		"video_id", videoID)
	r.noteEdgeCopiesLeft()
}
