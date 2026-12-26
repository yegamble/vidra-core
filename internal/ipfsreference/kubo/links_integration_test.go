//go:build ipfs_integration

package kubo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestIntegrationLinksReadOneBlock is the withdrawal walk against a real Kubo:
// Links must list a node's links from that node's own block, and must still
// list them when a child is gone. That second half is what Kubo's refs cannot
// do (it fetches every child it prints), and on the reference node a child
// that cannot be fetched is the normal state of a withdrawn video: the origin
// refuses its reads. The URL-reference node itself is not in CI; the profile
// smoke test in the meta repo covers it.
func TestIntegrationLinksReadOneBlock(t *testing.T) {
	api := os.Getenv("IPFS_TEST_API_URL")
	if api == "" {
		t.Skip("IPFS_TEST_API_URL not set; skipping real-kubo integration test")
	}
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("ci-unused\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(api, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	var parts []Part
	for _, f := range goldenTree() {
		parts = append(parts, Part{Name: f.name, Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(f.data)), nil
		}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	links := func(node string, dagPBAt []bool) []string {
		t.Helper()
		got, err := c.Links(ctx, node)
		if err != nil {
			t.Fatalf("Links(%s): %v", node, err)
		}
		if len(got) != len(dagPBAt) {
			t.Fatalf("Links(%s) = %v, want %d links", node, got, len(dagPBAt))
		}
		for i, want := range dagPBAt {
			if IsDagPB(got[i]) != want {
				t.Fatalf("Links(%s)[%d] = %s, dag-pb %v, want %v", node, i, got[i], !want, want)
			}
		}
		return got
	}
	// Another package's test may run repo/gc on this node at any moment, so the
	// tree is pinned while it is walked, and a node taken between the unpin and
	// the last listing starts the attempt again.
	for attempt := 1; ; attempt++ {
		root, err := c.AddCopy(ctx, parts)
		if err != nil || root != goldenReferenceRoot {
			t.Fatalf("AddCopy = %s, %v", root, err)
		}
		if err := c.PinAdd(ctx, root); err != nil {
			t.Fatal(err)
		}
		// Kubo orders a directory's links by name: 360p/, master.m3u8; then
		// index.m3u8, init.mp4, seg-00000.m4s (three 1 MiB leaves), seg-00001.m4s.
		top := links(root, []bool{true, false})
		files := links(top[0], []bool{false, false, true, false})
		leaves := links(files[2], []bool{false, false, false})
		if err := c.PinRm(ctx, root); err != nil {
			t.Fatal(err)
		}
		if refused, err := c.BlockRm(ctx, leaves[:1]); err != nil {
			t.Fatalf("BlockRm = %v, %v", refused, err)
		}
		after, err := c.Links(ctx, files[2])
		if errors.Is(err, ErrBlockNotFound) && attempt < 3 {
			continue
		}
		if err != nil || !slices.Equal(after, leaves) {
			t.Fatalf("with one child gone, Links = %v, %v; want the same %v", after, err, leaves)
		}
		if refused, err := c.BlockRm(ctx, files[2:3]); err != nil || len(refused) != 0 {
			t.Fatalf("BlockRm(node) = %v, %v", refused, err)
		}
		if _, err := c.Links(ctx, files[2]); !errors.Is(err, ErrBlockNotFound) {
			t.Fatalf("Links on a removed node = %v, want ErrBlockNotFound", err)
		}
		return
	}
}
