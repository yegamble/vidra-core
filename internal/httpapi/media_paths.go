package httpapi

import (
	"github.com/vidra/vidra-core/internal/mediaroute"
)

// The media route PATH grammar lives in internal/mediaroute, because the purge
// queue's worker builds these paths in a process where httpapi.Server does not
// exist (cmd/api skips constructing it at VIDRA_ROLE=worker). What stays here
// is the half that is genuinely this package's: the aliases below, so no call
// site had to change. (The HLS tree's key-to-route mapping went with the rest
// of the tree purge, to cdnpurge.AddHLSTreePaths.)
//
// TestMediaPathsMatchTheirRoutes still lives here and still asserts every
// builder against its route registration — the assertion has to run where the
// router is.

// apiBasePath is the prefix every REST route is registered under (server.go's
// api group).
const apiBasePath = mediaroute.APIBase

var (
	videoMediaPath             = mediaroute.Video
	videoThumbnailPath         = mediaroute.VideoThumbnail
	videoHLSChildPath          = mediaroute.HLSChild
	videoRenditionDownloadPath = mediaroute.RenditionDownload
	userImagePath              = mediaroute.UserImage
	channelImagePath           = mediaroute.ChannelImage
	playlistCoverPath          = mediaroute.PlaylistCover
)
