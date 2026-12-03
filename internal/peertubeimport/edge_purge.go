package peertubeimport

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/cdnpurge"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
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
func (im *Importer) replacedImagePaths(ctx context.Context, q imageRowReader, videoID uuid.UUID, fileKind string) ([]string, error) {
	if im.purgeEdge == nil {
		return nil, nil
	}
	// EVERY row of the kind, not the newest: the transaction deletes them all,
	// and duplicates are possible (nothing makes (video_id, kind) unique), so a
	// newest-only read would erase an older row's ?v= URL un-purged.
	files, err := q.ListVideoFiles(ctx, videoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var sums []string
	for _, f := range files {
		if f.Kind == fileKind {
			sums = append(sums, f.Sha256)
		}
	}
	if len(sums) == 0 {
		return nil, nil
	}
	v, err := q.GetVideoByID(ctx, videoID)
	if err != nil {
		return nil, err
	}
	if !edgeServable(v.Privacy, v.State) {
		return nil, nil
	}
	versions := mediaroute.ThumbnailVersions(sums)
	if len(versions) == 0 {
		versions = []string{""}
	}
	var paths []string
	for _, version := range versions {
		paths = append(paths, cdnpurge.ReplacedAssetPaths(videoID, fileKind, version)...)
	}
	return paths, nil
}

// imageRowReader is the two reads replacedImagePaths makes; *sqlcgen.Queries
// satisfies it.
type imageRowReader interface {
	ListVideoFiles(ctx context.Context, videoID uuid.UUID) ([]sqlcgen.VideoFile, error)
	GetVideoByID(ctx context.Context, id uuid.UUID) (sqlcgen.GetVideoByIDRow, error)
}

// withdrawal is what a re-sync could name of a withdrawn video's edge copies,
// carried across the commit from the read before it to the purge after it.
type withdrawal struct {
	paths    []string
	complete bool
	// readErr is why the row-backed URLs are missing from paths, if they are.
	readErr error
}

// withdrawnVideoPaths names what the edge could hold for a video a re-sync is
// about to move away from public+published; was and now are that fence before
// and after. Anything else returns nothing: a video that was not public had
// nothing cached, and one that stays public keeps its URLs valid.
//
// It never fails, because a takedown must not wait on the read that names its
// cached copies — the same flip-and-warn the request path applies. A failed
// read is answered with the URLs that need no row, the bare route of every
// edge-cacheable kind (purging one the video never had is harmless), and the
// error rides along so purgeWithdrawn can say what was lost: the poster's ?v=
// URL and the downloads derived from the ladder.
func (im *Importer) withdrawnVideoPaths(ctx context.Context, facts cdnpurge.VideoTreeFacts, videoID uuid.UUID, was, now bool) withdrawal {
	if im.purgeEdge == nil || !was || now {
		return withdrawal{complete: true}
	}
	// The ladder's children are named by listing the destination media store —
	// the same expansion the request path makes (cdnpurge.AddHLSTreePaths). A
	// store that cannot list leaves lister nil, and the set is then reported
	// short rather than complete.
	lister, _ := im.destMedia.(storage.ObjectLister)
	paths, complete, err := cdnpurge.VideoPathsWithTree(ctx, facts, lister, videoID)
	if err == nil {
		return withdrawal{paths: paths, complete: complete}
	}
	w := withdrawal{readErr: err}
	for _, kind := range mediaroute.EdgeCacheableVideoFileKinds {
		w.paths = append(w.paths, mediaroute.VideoFileKindPaths(videoID, kind, "")...)
	}
	return w
}

// replacedActorImagePath names the one URL a CDN edge could be holding for the
// avatar or banner the run is about to replace in place, or "" when there is
// nothing to invalidate. Read it BEFORE the write and purge AFTER it, as for a
// poster.
//
// Only a REPLACE has anything cached: the route answers a 200 that a shared
// cache may hold (identity images are served with unconditional eligibility), but
// an unset slot answers a PRIVATE 404 (unsetIdentityImage), which no shared cache
// stores — so filling an empty slot, and every decision that writes no image,
// names nothing. The URL is the stable one: the object key is derived from the
// owner and the extension, so the new bytes land behind the URL the edge holds.
//
// A channel is addressed by HANDLE, which has to be read. A failed read is
// returned, like replacedImagePaths: the image waits a run rather than being
// overwritten with its old URL's edge copy still unnamed.
func (im *Importer) replacedActorImagePath(ctx context.Context, t actorImageTarget) (string, error) {
	if im.purgeEdge == nil || t.action != actorImageReplace {
		return "", nil
	}
	if t.userID != uuid.Nil {
		return mediaroute.UserImage(t.userID, t.imageKind), nil
	}
	ch, err := im.q.GetChannelByID(ctx, t.channelID)
	if err != nil {
		return "", err
	}
	return mediaroute.ChannelImage(ch.Handle, t.imageKind), nil
}

// closedDownloadPaths names the download routes the edge could be holding for a
// video a re-sync is about to close downloads on while it STAYS public and
// published: stays is that fence before AND after, wasOpen/nowOpen the video's
// download_enabled before and after. Anything else returns nothing — a video
// that was not served had nothing cached, one that leaves is covered by the
// withdrawal's wider set, and opening downloads makes no cached copy wrong.
//
// The set is cdnpurge.DownloadPaths, the builder the request path and the queue
// use for the same flip, so the URLs cannot drift from the routes. Like
// withdrawnVideoPaths it never fails: a read that fails is answered with the
// three download routes any video may have, flagged incomplete, and the error
// rides along for the warning.
func (im *Importer) closedDownloadPaths(ctx context.Context, facts cdnpurge.DownloadFacts, videoID uuid.UUID, stays, wasOpen, nowOpen bool) withdrawal {
	if im.purgeEdge == nil || !stays || !wasOpen || nowOpen {
		return withdrawal{complete: true}
	}
	paths, err := cdnpurge.DownloadPaths(ctx, facts, videoID)
	if err == nil {
		return withdrawal{paths: paths, complete: true}
	}
	return withdrawal{readErr: err, paths: []string{
		mediaroute.Video(videoID, "/download/original"),
		mediaroute.Video(videoID, "/download/webm"),
		mediaroute.Video(videoID, "/download/audio"),
	}}
}

// purgeClosedDownloads purges a committed download closure's URLs. When the set
// is short (the read that names the per-rendition downloads failed) it warns
// once, naming the video, and counts it in the report like purgeWithdrawn: the hook's complete flag only reaches the retry queue
// when the edge refuses something, so without this an unfinished purge would
// read like a finished one.
func (im *Importer) purgeClosedDownloads(ctx context.Context, r *Report, videoID uuid.UUID, w withdrawal) {
	if im.purgeEdge == nil || len(w.paths) == 0 {
		return
	}
	im.purgeEdge(ctx, w.paths, w.complete)
	if w.complete {
		return
	}
	im.logger.WarnContext(ctx, "peertube import: downloads were closed on a video but its per-rendition download URLs could not be named, so the CDN edge may still serve them until its cache lifetime ends",
		"video_id", videoID, "error", w.readErr, "remedy", "purge this video's /download URLs at the CDN")
	r.noteEdgeCopiesLeft()
}

// purgeEdgePaths hands a committed change's stale URLs to the purge hook.
func (im *Importer) purgeEdgePaths(ctx context.Context, paths []string, complete bool) {
	if im.purgeEdge != nil && len(paths) > 0 {
		im.purgeEdge(ctx, paths, complete)
	}
}

// purgeWithdrawn purges a withdrawn video's URL set and, when that set is
// knowably short, says so twice: ONE warning naming the video and what could
// not be named, and one counted line in the report. The hook's complete flag
// only reaches the retry queue when the edge refuses something, so without
// this a takedown whose copies stayed cached would read exactly like one that
// finished.
func (im *Importer) purgeWithdrawn(ctx context.Context, r *Report, videoID uuid.UUID, w withdrawal) {
	if im.purgeEdge == nil || len(w.paths) == 0 {
		return
	}
	im.purgeEdge(ctx, w.paths, w.complete)
	if w.complete {
		return
	}
	// The ladder is listed from the destination media store, so what is left
	// unnamed is a tree that could not be listed in full: the store cannot
	// list, the listing failed or hit the cap, or an older generation's
	// children (whose ?v= tag is no longer recorded) are still in the store.
	notNamed := "stream segments the destination media store could not list in full (or whose generation tag is no longer recorded)"
	attrs := []any{"video_id", videoID}
	if w.readErr != nil {
		notNamed += ", the versioned poster URL and the downloads derived from the ladder (the read that names them failed)"
		attrs = append(attrs, "error", w.readErr)
	}
	attrs = append(attrs, "not_named", notNamed,
		"remedy", "purge this video's URLs at the CDN")
	im.logger.WarnContext(ctx, "peertube import: a withdrawn video's copies were NOT purged from the CDN edge in full; what this run cannot name stays served until the edge's cache lifetime ends",
		attrs...)
	r.noteEdgeCopiesLeft()
}
