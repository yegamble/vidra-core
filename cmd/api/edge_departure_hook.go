package main

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
)

// edgeDepartureServer is the HTTP server's whole-video snapshot-then-purge
// (httpapi.Server.VideoEdgeDeparture).
type edgeDepartureServer interface {
	VideoEdgeDeparture(ctx context.Context, videoID uuid.UUID) (purge func())
}

// replacedAssetPurger invalidates one in-place-replaced asset by the version it
// had before the replacement (cdnpurge.Service.PurgeReplacedAsset).
type replacedAssetPurger interface {
	PurgeReplacedAsset(ctx context.Context, videoID uuid.UUID, kind, replacedVersion string)
}

// replacedAssetPurgeFunc adapts a closure, because main builds the purge
// service after the video service's options.
type replacedAssetPurgeFunc func(ctx context.Context, videoID uuid.UUID, kind, replacedVersion string)

func (f replacedAssetPurgeFunc) PurgeReplacedAsset(ctx context.Context, videoID uuid.UUID, kind, replacedVersion string) {
	f(ctx, videoID, kind, replacedVersion)
}

// edgeDepartureHook is what video.WithEdgeDepartureHook is bound to.
//
// The full snapshot belongs to the HTTP server (it reads the ladder and lists
// its tree), and a worker-only process constructs none — yet that is exactly
// the process that finalizes a chunked upload when the roles are split. So
// server is asked on every call rather than captured: where it answers nil the
// hook falls back to the two assets that are overwritten at a URL which does
// not change with their bytes. The remaining URLs are NOT invalidated from a
// worker-only process.
func edgeDepartureHook(
	server func() edgeDepartureServer,
	posterVersions func(ctx context.Context, videoID uuid.UUID) ([]string, error),
	purger replacedAssetPurger,
) func(ctx context.Context, videoID uuid.UUID) func() {
	return func(ctx context.Context, videoID uuid.UUID) func() {
		if srv := server(); srv != nil {
			return srv.VideoEdgeDeparture(ctx, videoID)
		}
		// Read now: once the pipeline regenerates the poster, nothing remembers
		// the version an edge is holding it under. Every poster row's version,
		// because duplicates can exist; none still purges the bare URL.
		replaced, err := posterVersions(ctx, videoID)
		if err != nil {
			// The bare URL needs no row, so it is still purged below; what is lost
			// is every ?v= URL, and that is said at error level, with the video.
			slog.ErrorContext(ctx, "cdn purge: the poster versions could not be read; only the bare poster URL will be purged",
				"video_id", videoID.String(), "error", err)
		}
		if len(replaced) == 0 {
			replaced = []string{""}
		}
		return func() {
			for _, v := range replaced {
				purger.PurgeReplacedAsset(ctx, videoID, "thumbnail", v)
			}
			purger.PurgeReplacedAsset(ctx, videoID, "storyboard", "")
		}
	}
}
