package kubo

import (
	"context"
	"net/http"
	"testing"

	"github.com/vidra/vidra-core/internal/ipfs"
)

// The withdrawal calls run offline (Kubo's global "offline" option, honoured
// through cmdenv.GetApi by refs and block/rm in v0.43.0): with routing off, a
// block missing from this node must fail at once, not wait for a timeout.
// filestore/ls reads only the local filestore and ignores the option.
func TestRefsNeverRecursive(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) {
		rows(w, map[string]string{"Ref": leafCID}, map[string]string{"Ref": rootCID})
	})
	refs, err := c.Refs(context.Background(), rootCID)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 || refs[0] != leafCID || refs[1] != rootCID {
		t.Fatalf("refs = %v", refs)
	}
	if got := f.calls[0].URL.RawQuery; got != "arg="+rootCID+"&offline=true" {
		t.Fatalf("refs query = %q, want the arg, offline, and no recursive flag", got)
	}
	// Opening a raw leaf on this node reads it from the bucket; refs is for
	// dag-pb nodes only.
	if _, err := c.Refs(context.Background(), leafCID); err == nil || len(f.calls) != 1 {
		t.Fatal("Refs was sent a raw leaf")
	}
}

func TestBlockRmReportsRefusals(t *testing.T) {
	other := ipfs.RawLeafCIDv1([]byte("other"))
	f, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Stream-Error")
		rows(w, map[string]string{"Hash": leafCID}, map[string]string{"Hash": other, "Error": "pinned: recursive"})
		w.Header().Set("X-Stream-Error", "some blocks not removed")
	})
	refused, err := c.BlockRm(context.Background(), []string{leafCID, other})
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 1 || refused[other] != "pinned: recursive" {
		t.Fatalf("refused = %v", refused)
	}
	if got := f.calls[0].URL.RawQuery; got != "arg="+leafCID+"&arg="+other+"&offline=true" {
		t.Fatalf("block/rm query = %q", got)
	}
}

func TestBlockRmFailsOnUnaccountedBlock(t *testing.T) {
	other := ipfs.RawLeafCIDv1([]byte("other"))
	_, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) {
		rows(w, map[string]string{"Hash": leafCID})
	})
	if _, err := c.BlockRm(context.Background(), []string{leafCID, other}); err == nil {
		t.Fatal("BlockRm accepted a response missing a requested block")
	}
	if _, err := c.BlockRm(context.Background(), []string{other}); err == nil {
		t.Fatal("BlockRm accepted a block it did not ask to remove")
	}
}

func TestFilestoreLs(t *testing.T) {
	f, c := newFake(t, func(w http.ResponseWriter, _ *http.Request) {
		rows(w, map[string]any{"Status": 0, "Key": map[string]string{"/": leafCID},
			"FilePath": "http://origin.invalid/v1/references/v/o", "Offset": 1048576, "Size": 1048576})
	})
	entries, err := c.FilestoreLs(context.Background(), leafCID)
	if err != nil {
		t.Fatal(err)
	}
	want := FilestoreEntry{Key: leafCID, FilePath: "http://origin.invalid/v1/references/v/o", Offset: 1 << 20, Size: 1 << 20}
	if len(entries) != 1 || entries[0] != want {
		t.Fatalf("entries = %+v", entries)
	}
	if got := f.calls[0].URL.RawQuery; got != "arg="+leafCID+"&offline=true" {
		t.Fatalf("filestore/ls query = %q", got)
	}
}
