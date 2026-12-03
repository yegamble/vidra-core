// Package mediaroute is the ONE place a media route's PATH is written down as a
// value rather than as a route registration.
//
// It exists because the CDN's origin is this API (internal/cdn): the edge holds
// its entries under the api's own media URLs, so an invalidation has to name a
// URL, and the code that fires an invalidation runs outside any request — after
// a deletion, a privacy flip, an image replacement — with no echo.Context to
// read a path from. Every builder here is a pure function of ids the caller
// already holds, and each is asserted against its route registration by
// internal/httpapi's TestMediaPathsMatchTheirRoutes so the two cannot drift.
//
// IT IS A PACKAGE RATHER THAN A FILE IN internal/httpapi because the purge
// queue's worker (internal/cdnpurge) has to build these paths too, and it runs
// in a process where no HTTP server exists: cmd/api does not construct
// httpapi.Server at VIDRA_ROLE=worker. A second copy of the grammar in the
// worker is exactly the drift this package prevents — the URL a takedown names
// and the URL a viewer requests must be one construction or a purge silently
// invalidates nothing.
//
// WHAT A PATH IS HERE: rooted, already URL-safe, and carrying whatever query
// makes it the URL a viewer would actually request (the ?v= generation tag on
// an HLS child, ?audio=false on the video-only rendition download). It is NOT
// escaped again downstream — see cdn.edgeSuffix — so anything that could need
// escaping is escaped here.
package mediaroute

import (
	"net/url"
	"slices"
	"strconv"

	"github.com/google/uuid"
)

// APIBase is the prefix every REST route is registered under (httpapi's api
// group). It lives here so the path builders and the router share one
// definition.
const APIBase = "/api/v1"

// HLSVersionParam is the query parameter carrying an HLS child's generation
// tag. It is the cache key's mutable half: the bytes behind a given ?v= are
// immutable, which is what lets them be cached for a year.
const HLSVersionParam = "v"

// Video builds /api/v1/videos/<id><suffix>. suffix starts with "/".
func Video(videoID uuid.UUID, suffix string) string {
	return APIBase + "/videos/" + videoID.String() + suffix
}

// HLSChild is the route path for one file under a video's streaming tree:
// /api/v1/videos/<id>/hls/<rendition>/<file>, carrying the generation version
// that makes it immutable.
//
// version is the ?v= tag (httpapi's hlsCacheVersion); empty omits the query,
// which is the unversioned compatibility URL. rel is the tree-relative
// "<rendition>/<file>", which is exactly how handleGetHLSFile composes the
// storage key back from the route — the ladder's on-disk layout and its URL
// layout are the same shape, and that is what makes this mapping a rename
// rather than a translation.
func HLSChild(videoID uuid.UUID, rel, version string) string {
	p := Video(videoID, "/hls/"+rel)
	if version == "" {
		return p
	}
	return p + "?" + HLSVersionParam + "=" + url.QueryEscape(version)
}

// RenditionDownload is /api/v1/videos/<id>/download/hls/<height>, with
// includeAudio=false adding the ?audio=false the handler selects on. Both forms
// are separately reachable and therefore separately cached.
func RenditionDownload(videoID uuid.UUID, height int, includeAudio bool) string {
	p := Video(videoID, "/download/hls/"+strconv.Itoa(height))
	if includeAudio {
		return p
	}
	return p + "?audio=false"
}

// UserImage and ChannelImage are the identity-image routes. A channel is
// addressed by HANDLE, not id, so the handle is escaped: it is the one path
// component here that is not a uuid or a fixed word.
func UserImage(userID uuid.UUID, kind string) string {
	return APIBase + "/users/" + userID.String() + "/" + kind
}

// ChannelImage returns "" for an empty handle rather than a path with a hole in
// it: an unaddressable image is one there is nothing to invalidate for, and the
// callers treat "" as exactly that.
func ChannelImage(handle, kind string) string {
	if handle == "" {
		return ""
	}
	return APIBase + "/channels/" + url.PathEscape(handle) + "/" + kind
}

// PlaylistCover is the playlist cover route.
func PlaylistCover(playlistID uuid.UUID) string {
	return APIBase + "/playlists/" + playlistID.String() + "/thumbnail"
}

// ThumbnailVersionParam is the query parameter carrying a video poster's
// version token — the same letter the HLS children use, for the same job.
const ThumbnailVersionParam = "v"

// thumbnailVersionLen is how much of the digest the token keeps: 128 bits.
// Telling one video's successive posters apart needs far less, but the token
// is the key a long-lived cache entry sits under, so two different posters of
// one video must not be made to share it by anyone who can choose the bytes.
const thumbnailVersionLen = 32

// ThumbnailVersion is the version token of a poster whose video_files.sha256
// is sha256: the digest's first 32 hex characters, or "" when there is no
// version to speak of.
//
// The column has two states that are NOT digests (migration 0106): ” for a row
// not hashed yet, and the backfill's 'missing' sentinel for a row whose object
// is gone. Neither names bytes, so neither may become a cache key. Rather than
// listing those two, anything that is not a full lowercase hex SHA-256 — the
// only thing the write paths record — yields no version: a third sentinel
// added later then fails safe instead of being truncated into a token.
func ThumbnailVersion(sha256 string) string {
	if len(sha256) != 64 {
		return ""
	}
	for i := 0; i < len(sha256); i++ {
		if c := sha256[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return sha256[:thumbnailVersionLen]
}

// VideoThumbnail is the poster route, /api/v1/videos/<id>/thumbnail, carrying
// the version token when there is one. An empty version is the bare URL every
// feed, embed and share link already names.
func VideoThumbnail(videoID uuid.UUID, version string) string {
	p := Video(videoID, "/thumbnail")
	if version == "" {
		return p
	}
	return p + "?" + ThumbnailVersionParam + "=" + url.QueryEscape(version)
}

// VideoThumbnailPurgePaths names every URL one poster can be cached under: the
// bare URL ALWAYS, plus the versioned URL of the bytes whose token is version.
//
// Both, because they are separate edge entries with separate lifetimes. The
// versioned one is where a long-lived entry sits, so an invalidation that named
// only the bare URL would leave a replaced or taken-down image fetchable for
// as long as that entry lives. One function so that every purge site names the
// same pair — the request-path snapshot and the queue's worker cannot drift.
func VideoThumbnailPurgePaths(videoID uuid.UUID, version string) []string {
	paths := []string{VideoThumbnail(videoID, "")}
	if version != "" {
		paths = append(paths, VideoThumbnail(videoID, version))
	}
	return paths
}

// ThumbnailVersions is the distinct version tokens of a set of poster rows'
// sha256 columns, in order, leaving out any that name no bytes.
//
// A video can hold more than one thumbnail row (concurrent replacements leave
// duplicates), and an edge may hold ANY of their ?v= URLs: the newest row is not
// the only entry a takedown has to reach.
func ThumbnailVersions(sha256s []string) []string {
	var out []string
	for _, sum := range sha256s {
		if v := ThumbnailVersion(sum); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// VideoThumbnailPurgePathsAll is VideoThumbnailPurgePaths for several poster
// versions at once: the bare URL once, then each distinct version's URL.
func VideoThumbnailPurgePathsAll(videoID uuid.UUID, versions []string) []string {
	paths := []string{VideoThumbnail(videoID, "")}
	for _, v := range versions {
		if p := VideoThumbnail(videoID, v); v != "" && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// EdgeCacheableVideoFileKinds are the video_files kinds whose objects a CDN
// edge can be holding: every one of them is served through a Redirectable
// delivery.Class under the Eligible fence.
//
// Deliberately absent: "storyboard_vtt" (delivery.Redirectable is false for
// ClassStoryboardVTT — its cues reference the sprite relatively, so it is never
// served from anywhere but the origin and can never be at the edge) and
// captions (they never go through the resolver at all; they are streamed by
// httpapi's serveMediaAsset's non-resolver sibling).
//
// It lives here, with VideoFileKindPaths, because the PeerTube importer names
// the same set after a re-sync takes a video private, in processes that have
// no httpapi.Server.
var EdgeCacheableVideoFileKinds = []string{"original", "thumbnail", "webm", "storyboard"}

// VideoFileKindPaths maps a video_files kind onto the media route paths that
// kind's object is REACHABLE at. More than one for two of them, which is the
// whole reason this seam moved from keys to URLs: an original answers both the
// playback route and the official download, and each is its own edge entry.
//
// sha256 is the row's content hash, and only the poster uses it: a poster is
// reachable at its bare URL AND at the ?v= URL of the bytes it holds now, and
// the snapshot is the last moment that version can be read — a deletion removes
// the row that records it.
func VideoFileKindPaths(videoID uuid.UUID, kind, sha256 string) []string {
	switch kind {
	case "original":
		return []string{
			Video(videoID, "/original"),
			Video(videoID, "/download/original"),
		}
	case "webm":
		return []string{
			Video(videoID, "/webm"),
			Video(videoID, "/download/webm"),
		}
	case "thumbnail":
		return VideoThumbnailPurgePaths(videoID, ThumbnailVersion(sha256))
	case "storyboard":
		return []string{Video(videoID, "/storyboard.jpg")}
	default:
		return nil
	}
}
