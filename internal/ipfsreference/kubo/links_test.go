package kubo

import (
	"context"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/ipfs"
)

// pbNode encodes a dag-pb node the way Kubo 0.43 writes one: links first, each
// with its name and size, then the node's own data.
func pbNode(t *testing.T, data string, links ...string) []byte {
	t.Helper()
	field := func(b []byte, key byte, v []byte) []byte {
		return append(binary.AppendUvarint(append(b, key), uint64(len(v))), v...)
	}
	var node []byte
	for i, id := range links {
		hash, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(id[1:]))
		if err != nil {
			t.Fatal(err)
		}
		link := field(field(nil, 0x0a, hash), 0x12, []byte{'f', byte('0' + i)})
		link = binary.AppendUvarint(append(link, 0x18), uint64(1<<20+i))
		node = field(node, 0x12, link)
	}
	return field(node, 0x0a, []byte(data))
}

// Links reads exactly one block (block/get, offline) and decodes it here.
// Kubo's refs is not used: it fetches every child it prints, so on a node
// that stores URL references it reads each media chunk through the origin,
// and fails for good once the origin refuses a withdrawn video.
func TestLinksReadsOneBlockAndOpensNoChild(t *testing.T) {
	file := ipfs.DirCIDv1([]byte("a file's own node"))
	block := pbNode(t, "\x08\x01", leafCID, file, leafCID)
	node := ipfs.DirCIDv1(block)
	f, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(block) })
	links, err := c.Links(context.Background(), node)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 3 || links[0] != leafCID || links[1] != file || links[2] != leafCID {
		t.Fatalf("links = %v, want every link in block order", links)
	}
	if len(f.calls) != 1 || f.calls[0].URL.Path != "/api/v0/block/get" || f.calls[0].URL.RawQuery != "arg="+node+"&offline=true" {
		t.Fatalf("calls = %d, first %s?%s", len(f.calls), f.calls[0].URL.Path, f.calls[0].URL.RawQuery)
	}
	// Opening a raw leaf on this node reads it from the bucket.
	if _, err := c.Links(context.Background(), leafCID); err == nil || len(f.calls) != 1 {
		t.Fatal("Links was sent a raw leaf")
	}
}

// The node's answer is checked against the CID that was asked for, so a wrong
// block can never name the blocks a withdrawal removes.
func TestLinksRefusesBytesThatAreNotTheBlock(t *testing.T) {
	block := pbNode(t, "", leafCID)
	for name, body := range map[string][]byte{
		"another block":  pbNode(t, "", rootCID),
		"oversized":      make([]byte, maxNodeBytes+1),
		"truncated link": block[:len(block)-3],
	} {
		_, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
		node := ipfs.DirCIDv1(block)
		if name == "truncated link" {
			node = ipfs.DirCIDv1(body)
		}
		if links, err := c.Links(context.Background(), node); err == nil {
			t.Errorf("%s: links = %v, want an error", name, links)
		}
	}
	// A link that is not a CID this node can hold (here a CIDv0-style bare
	// multihash) is refused, not passed on to block/rm.
	bad := append([]byte{0x12, 0x24, 0x0a, 0x22, 0x12, 0x20}, make([]byte, 32)...)
	_, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bad) })
	if links, err := c.Links(context.Background(), ipfs.DirCIDv1(bad)); err == nil {
		t.Errorf("links = %v, want the malformed link refused", links)
	}
}

// Kubo names a missing block by its multihash, as a raw CID, whatever codec
// was asked for (seen on 0.43.2). Only that answer is ErrBlockNotFound: the
// sweep reads it as "this subtree is already gone".
func TestLinksNotFoundIsOnlyKubosOwnAnswerForThatBlock(t *testing.T) {
	asRaw := ipfs.RawLeafCIDv1([]byte("root"))
	for message, want := range map[string]bool{
		"block was not found locally (offline): ipld: could not find " + asRaw:   true,
		"block was not found locally (offline): ipld: could not find " + rootCID: true,
		"block was not found locally (offline): ipld: could not find " + leafCID: false,
		"routing: not found": false,
	} {
		_, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"Message":"` + message + `","Code":0,"Type":"error"}`))
		})
		_, err := c.Links(context.Background(), rootCID)
		if err == nil || errors.Is(err, ErrBlockNotFound) != want {
			t.Errorf("%q: err = %v, want not-found %v", message, err, want)
		}
	}
}
