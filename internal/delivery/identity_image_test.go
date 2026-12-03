package delivery

import (
	"context"
	"testing"
)

// TestIdentityImagesAreHeldLongOnlyByTheEdge. An avatar, banner or public
// playlist cover changes rarely and a replacement is purged at the edge by
// name, so the edge may keep one for an hour. A browser cannot be purged and
// the URL carries no version, so nothing a browser or an intermediary reads
// moves: Cache-Control is exactly what it was, and only CDN-Cache-Control
// (read by the edge and by nothing else) carries the hour.
func TestIdentityImagesAreHeldLongOnlyByTheEdge(t *testing.T) {
	c := New()
	for _, class := range []Class{ClassAvatar, ClassBanner, ClassPlaylistCover} {
		for _, tc := range []struct {
			name     string
			req      Request
			wantCC   string
			wantEdge string
		}{
			{"viewer", Request{Eligible: true}, CacheShortLived, ""},
			{"edge fetch", Request{Eligible: true, FromEdge: true}, CacheSharedShortLived, "max-age=3600"},
			{"edge fetch, not declared public", Request{FromEdge: true}, CacheShortLived, ""},
			{"edge fetch, unpurgeable URL", Request{Eligible: true, FromEdge: true, Unpurgeable: true}, CacheSharedShortLived, ""},
			{"credentialed viewer", Request{Eligible: true, Credentialed: true}, CacheNoStore, ""},
			{"credentialed edge fetch", Request{Eligible: true, FromEdge: true, Credentialed: true}, CacheNoStore, ""},
		} {
			req := tc.req
			req.Path, req.Class = "/x", class
			sources := c.Resolve(context.Background(), req)
			got := sources[len(sources)-1]
			if got.CacheControl != tc.wantCC || got.EdgeCacheControl != tc.wantEdge {
				t.Errorf("%s %s: Cache-Control %q / edge %q, want %q / %q",
					class, tc.name, got.CacheControl, got.EdgeCacheControl, tc.wantCC, tc.wantEdge)
			}
		}
	}
	// No other short-lived class is touched.
	for _, class := range []Class{ClassStoryboard, ClassStoryboardVTT, ClassCaption} {
		sources := c.Resolve(context.Background(), Request{Path: "/x", Class: class, Eligible: true, FromEdge: true})
		if got := sources[len(sources)-1]; got.EdgeCacheControl != "" || got.CacheControl != CacheSharedShortLived {
			t.Errorf("%s: Cache-Control %q / edge %q", class, got.CacheControl, got.EdgeCacheControl)
		}
	}
}
