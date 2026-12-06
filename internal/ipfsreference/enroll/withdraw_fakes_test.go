package enroll

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/ipfsreference/kubo"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The sweep's ledger reads, over fakeLedger (fakes_test.go).

func (f *fakeLedger) ListReferencePinsLeavingGate(_ context.Context, lim int32) ([]sqlcgen.IpfsReferencePin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlcgen.IpfsReferencePin
	for _, p := range f.sorted() {
		if p.State == "pinned" && f.view[p.VideoID] != p.MasterKey && int32(len(out)) < lim {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (f *fakeLedger) ListHeldReferencePinsByRoot(_ context.Context, root string) ([]sqlcgen.IpfsReferencePin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rootLookups == nil {
		f.rootLookups = map[string]int{}
	}
	f.rootLookups[root]++
	var out []sqlcgen.IpfsReferencePin
	for _, p := range f.sorted() {
		if (p.State == "pinned" || p.State == "withdrawing") && p.RootCid != nil && *p.RootCid == root {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (f *fakeLedger) ListEnrollingReferencePinsWithRoot(_ context.Context, lim int32) ([]sqlcgen.IpfsReferencePin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlcgen.IpfsReferencePin
	for _, p := range f.sorted() {
		if p.State == "enrolling" && p.RootCid != nil && int32(len(out)) < lim {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (f *fakeLedger) sorted() []*sqlcgen.IpfsReferencePin {
	var ps []*sqlcgen.IpfsReferencePin
	for _, p := range f.pins {
		ps = append(ps, p)
	}
	slices.SortFunc(ps, func(a, b *sqlcgen.IpfsReferencePin) int { return int(a.ID - b.ID) })
	return ps
}

// fakeKubo models the reference node's blockstore as Kubo keeps it: one entry
// per block, so a block two videos share keeps the origin URL of whichever
// video added it first; a dag-pb node is always stored, never referenced.
type fakeKubo struct {
	t      *testing.T
	blocks map[string]string   // cid -> origin URL it is read from ("" = stored)
	links  map[string][]string // dag-pb node -> its links
	pins   map[string]bool     // recursive pins
	broken map[string]bool     // block/rm fails for these (a transient error)
	// refsErr fails Refs on a node; viaOverride, when set, replaces the root a
	// "pinned via" refusal names.
	refsErr     map[string]error
	stall       map[string]bool // Refs on these waits for the context to end
	viaOverride string
	refsOn      []string
}

func newFakeKubo(t *testing.T) *fakeKubo {
	return &fakeKubo{t: t, blocks: map[string]string{}, links: map[string][]string{}, pins: map[string]bool{}, broken: map[string]bool{},
		refsErr: map[string]error{}, stall: map[string]bool{}}
}

func cidOf(codec byte, label string) string {
	sum := sha256.Sum256([]byte(label))
	raw := append([]byte{0x01, codec, 0x12, 0x20}, sum[:]...)
	return "b" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))
}

// add enrols a tree for video: one file per element of files, each a dag-pb
// node over raw leaves named by their content, wrapped in one directory, and
// pins it. It returns the root and records it on the video's pinned row (the
// re-armed one when the video already has a row). A block already stored keeps
// the URL of the video that added it first, as Kubo does.
func (k *fakeKubo) add(l *fakeLedger, video uuid.UUID, files ...[]string) string {
	var fileNodes []string
	for _, leaves := range files {
		var ids []string
		for _, content := range leaves {
			id := cidOf(0x55, content)
			if _, ok := k.blocks[id]; !ok {
				oid := sha256.Sum256([]byte(video.String() + content))
				k.blocks[id] = ipfsreference.OriginBase + "/v1/references/" + video.String() + "/" + hex.EncodeToString(oid[:])
			}
			ids = append(ids, id)
		}
		node := cidOf(0x70, strings.Join(ids, ","))
		k.blocks[node], k.links[node] = "", ids
		fileNodes = append(fileNodes, node)
	}
	root := cidOf(0x70, strings.Join(fileNodes, ","))
	k.blocks[root], k.links[root], k.pins[root] = "", fileNodes, true
	if p := l.find(video, dir(video, 1)+"master.m3u8"); p != nil {
		p.State, p.RootCid = "pinned", &root
		return root
	}
	l.nextID++
	l.pins[l.nextID] = &sqlcgen.IpfsReferencePin{ID: l.nextID, VideoID: video, MasterKey: dir(video, 1) + "master.m3u8",
		State: "pinned", RootCid: &root}
	l.view[video] = dir(video, 1) + "master.m3u8"
	return root
}

func (k *fakeKubo) PinRm(_ context.Context, root string) error {
	if !k.pins[root] {
		return errors.New("kubo: pin/rm: not pinned or pinned indirectly")
	}
	delete(k.pins, root)
	return nil
}

func (k *fakeKubo) Refs(ctx context.Context, node string) ([]string, error) {
	if k.stall[node] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if !kubo.IsDagPB(node) {
		k.t.Errorf("Refs on %s, which is not a dag-pb node: opening a raw leaf reads the bucket", node)
	}
	k.refsOn = append(k.refsOn, node)
	if err := k.refsErr[node]; err != nil {
		return nil, err
	}
	if _, ok := k.blocks[node]; !ok {
		return nil, errors.New("kubo: refs: block was not found locally (offline): ipld: could not find " + node)
	}
	return k.links[node], nil
}

// via is the pinned root that reaches id, as Kubo's "pinned via" names it.
func (k *fakeKubo) via(id string) string {
	var reach func(node string) bool
	reach = func(node string) bool {
		return node == id || slices.ContainsFunc(k.links[node], reach)
	}
	// Deterministic: the same refusal names the same root every time.
	for _, root := range slices.Sorted(maps.Keys(k.pins)) {
		if reach(root) {
			return root
		}
	}
	return ""
}

func (k *fakeKubo) BlockRm(_ context.Context, ids []string) (map[string]string, error) {
	refused := map[string]string{}
	for _, id := range ids {
		_, ok := k.blocks[id]
		switch via := k.via(id); {
		case !ok:
			refused[id] = "ipld: could not find " + id
		case k.broken[id]:
			refused[id] = "datastore: i/o timeout"
		case via == id:
			refused[id] = "pinned: recursive"
		case via != "" && k.viaOverride != "":
			refused[id] = "pinned via " + k.viaOverride
		case via != "":
			refused[id] = "pinned via " + via
		default:
			delete(k.blocks, id)
		}
	}
	return refused, nil
}

func (k *fakeKubo) FilestoreLs(_ context.Context, id string) ([]kubo.FilestoreEntry, error) {
	if url := k.blocks[id]; url != "" {
		return []kubo.FilestoreEntry{{Key: id, FilePath: url}}, nil
	}
	return nil, nil
}

// referencing lists the blocks still read from video's origin URLs.
func (k *fakeKubo) referencing(video uuid.UUID) []string {
	var out []string
	for id, url := range k.blocks {
		if strings.Contains(url, "/v1/references/"+video.String()+"/") {
			out = append(out, id)
		}
	}
	return out
}
