package blobverify

import (
	"errors"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediagc"
	"github.com/vidra/vidra-core/internal/mediaroute"
)

// resolveHLSReference never fetches a URL. It confines a stored reference to
// the promoted master's exact tree and the child shapes its HTTP route serves
// for the recorded format (mediaroute.ResolveHLSReference).
func resolveHLSReference(pl mediagc.PlaylistRef, parent, raw string) (string, error) {
	if pl.Format != media.HLSFormatTS && pl.Format != media.HLSFormatCMAF {
		return "", errors.New("unsupported recorded HLS format")
	}
	return mediaroute.ResolveHLSReference(pl.MasterKey, pl.Format == media.HLSFormatCMAF, parent, raw)
}
