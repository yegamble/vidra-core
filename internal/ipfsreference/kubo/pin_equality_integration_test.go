//go:build ipfs_integration

package kubo

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// goldenReferenceRoot is the root of goldenTree() added with the frozen
// parameters (spec §0.5: 1 MiB chunker, CIDv1, raw leaves, wrapped). It was
// computed once and is written out so that a change to any parameter, to the
// client's multipart encoding, or to Kubo's UnixFS defaults fails CI instead of
// silently giving every enrolled video a second root for the same bytes.
//
// Reproduce it outside Go: write goldenTree() to a directory and run
//
//	ipfs add -r -Q -n --cid-version=1 --raw-leaves --chunker=size-1048576 <dir>
const goldenReferenceRoot = "bafybeibnizrfodvyxgqsz72njdtn4jzwzvmozyz3owdc5neau5grn7soa4"

// goldenTree is a small HLS generation built from a fixed seed. Its sizes are
// chosen so the root depends on the chunker: one segment spans three 1 MiB
// leaves under one parent, and one is a single leaf that a 256 KiB chunker
// would have split.
func goldenTree() []struct {
	name string
	data []byte
} {
	rng := rand.New(rand.NewChaCha8([32]byte{'v', 'i', 'd', 'r', 'a'}))
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	}
	return []struct {
		name string
		data []byte
	}{
		{"master.m3u8", []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\n360p/index.m3u8\n")},
		{"360p/index.m3u8", []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:4\n#EXT-X-MAP:URI=\"init.mp4\"\n" +
			"#EXTINF:4.0,\nseg-00000.m4s\n#EXTINF:2.0,\nseg-00001.m4s\n#EXT-X-ENDLIST\n")},
		{"360p/init.mp4", random(1200)},
		{"360p/seg-00000.m4s", random(2<<20 + 333_333)},
		{"360p/seg-00001.m4s", random(700_001)},
	}
}

// TestIntegrationReferencePinEquality is the "Kubo pin-equality check in CI"
// (spec §0.3): the reference client's copy add of a fixed tree must produce the
// golden root on the CI Kubo. It uses AddCopy because the CI node has no
// URLStore; that a nocopy add of the same tree gives the same root is not
// proven here and stays with the profile smoke test.
func TestIntegrationReferencePinEquality(t *testing.T) {
	api := os.Getenv("IPFS_TEST_API_URL")
	if api == "" {
		t.Skip("IPFS_TEST_API_URL not set; skipping real-kubo integration test")
	}
	// The CI node has no API authorisations, so any well-formed token is
	// accepted; New still insists on a private token file.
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
		data := f.data
		parts = append(parts, Part{Name: f.name, Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	root, err := c.AddCopy(ctx, parts)
	if err != nil {
		t.Fatalf("AddCopy: %v", err)
	}
	if root != goldenReferenceRoot {
		t.Fatalf("root = %s, want the golden %s: a frozen parameter, the client's encoding or Kubo's UnixFS layout changed", root, goldenReferenceRoot)
	}
}
