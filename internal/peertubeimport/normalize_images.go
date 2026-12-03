package peertubeimport

import (
	"context"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/profileimage"
)

// Images carried from a source instance are re-encoded to imagenorm's size
// bound for their slot (avatars and banners: the same classes the upload routes
// use; posters: the Poster class), instead of being stored at whatever size the
// source held. Only images imported AFTER this change are affected; ones already
// stored at full size are not revisited. Normalising is best-effort: when it cannot be done the ORIGINAL
// bytes are stored, exactly as before, so an entity never fails on its picture.
//
// Re-run safety does not depend on the bytes: every "already carried" decision
// here compares the fingerprint of what THIS instance stored (key + stored
// size, recorded by the write itself) with what the slot holds now, never the
// source's bytes, so storing a smaller object changes nothing about it.
//
// Concurrency is the importer's own worker limit (lazyStaticConcurrency);
// imagenorm's process-wide decode budget bounds memory on top.

// actorImageNormClass is the size bound for an avatar or banner slot, the same
// classes the upload routes use.
func actorImageNormClass(imageKind string) imagenorm.Class {
	if imageKind == profileimage.KindBanner {
		return imagenorm.Banner
	}
	return imagenorm.Avatar
}

// normalizeImported returns the bytes and extension to store for an imported
// image, and whether they are the re-encoded image.
func normalizeImported(ctx context.Context, class imagenorm.Class, body []byte, ext string) ([]byte, string, bool) {
	s := imagenorm.BestEffort(ctx, class, body, ext, imageContentTypeForExt(ext))
	return s.Data, s.Ext, s.Normalized
}
