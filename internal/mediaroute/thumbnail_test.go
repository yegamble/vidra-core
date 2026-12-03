package mediaroute

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestThumbnailVersion(t *testing.T) {
	digest := strings.Repeat("0123456789abcdef", 4)
	cases := []struct{ name, sha256, want string }{
		{"a recorded digest", digest, "<prefix of the digest>"},
		// video_files.sha256's two non-digest states (migration 0106): neither
		// names bytes, so neither may become a cache key.
		{"not hashed yet", "", ""},
		{"the backfill's dangling-reference sentinel", "missing", ""},
		// Anything else that is not a digest is refused rather than truncated:
		// a token is a claim about bytes, and only a digest can make it.
		{"too short", "0123456789abcdef", ""},
		{"not hex", strings.Repeat("z", 64), ""},
		{"uppercase is not what the writer records", strings.ToUpper(digest), ""},
	}
	for _, tc := range cases {
		got := ThumbnailVersion(tc.sha256)
		if tc.want == "<prefix of the digest>" {
			// The token's length is the helper's business; what is pinned is that
			// it is a non-empty leading slice of the digest.
			if got == "" || !strings.HasPrefix(tc.sha256, got) {
				t.Errorf("%s: ThumbnailVersion(%q) = %q, want a non-empty prefix of the digest", tc.name, tc.sha256, got)
			}
			continue
		}
		if got != tc.want {
			t.Errorf("%s: ThumbnailVersion(%q) = %q, want %q", tc.name, tc.sha256, got, tc.want)
		}
	}
}

// The token keys a long-lived cache entry, so its width is a decision and not
// an accident: 128 bits, so that two different posters of one video cannot be
// made to share one.
func TestThumbnailVersionIs128Bits(t *testing.T) {
	if got := ThumbnailVersion(strings.Repeat("0123456789abcdef", 4)); len(got) != 32 {
		t.Errorf("ThumbnailVersion = %q (%d hex), want 32", got, len(got))
	}
}

func TestVideoThumbnailPaths(t *testing.T) {
	id := uuid.MustParse("00000000-0000-0000-0000-0000000000aa")
	bare := "/api/v1/videos/" + id.String() + "/thumbnail"
	if got := VideoThumbnail(id, ""); got != bare {
		t.Errorf("unversioned = %q, want %q", got, bare)
	}
	if got, want := VideoThumbnail(id, "0123456789abcdef"), bare+"?v=0123456789abcdef"; got != want {
		t.Errorf("versioned = %q, want %q", got, want)
	}
	// An invalidation names the bare URL ALWAYS: it is the one every feed,
	// embed and share link requests, whatever version exists.
	if got := VideoThumbnailPurgePaths(id, ""); len(got) != 1 || got[0] != bare {
		t.Errorf("purge paths without a version = %v, want [%s]", got, bare)
	}
	got := VideoThumbnailPurgePaths(id, "0123456789abcdef")
	if len(got) != 2 || got[0] != bare || got[1] != bare+"?v=0123456789abcdef" {
		t.Errorf("purge paths with a version = %v, want the bare and the versioned URL", got)
	}
}

// A video can hold more than one poster row (concurrent replacements leave
// duplicates), and an edge may hold ANY of their versioned URLs. The set is
// every distinct version, in row order, and never a sentinel or a repeat.
func TestThumbnailVersionsAndAllPurgePaths(t *testing.T) {
	id := uuid.MustParse("00000000-0000-0000-0000-0000000000aa")
	a, b := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	got := ThumbnailVersions([]string{a, "", "missing", b, a})
	if want := []string{ThumbnailVersion(a), ThumbnailVersion(b)}; !slices.Equal(got, want) {
		t.Fatalf("versions = %v, want %v", got, want)
	}
	bare := VideoThumbnail(id, "")
	want := []string{bare, VideoThumbnail(id, ThumbnailVersion(a)), VideoThumbnail(id, ThumbnailVersion(b))}
	if got := VideoThumbnailPurgePathsAll(id, ThumbnailVersions([]string{a, b, a})); !slices.Equal(got, want) {
		t.Errorf("paths = %v, want %v", got, want)
	}
	if got := VideoThumbnailPurgePathsAll(id, nil); !slices.Equal(got, []string{bare}) {
		t.Errorf("no versions = %v, want only the bare URL", got)
	}
}
