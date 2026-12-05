package ipfsreference

import (
	"net/url"
	"testing"
)

// The add query is frozen by the 2026-12-05 rulings (spec §0.5): changing any
// of these after the first catalogue enrolment produces different roots for
// the same bytes, so every enrolled video would have to be re-read from the
// bucket. This literal is deliberately written out rather than derived from the
// constants, so an edit to either side fails here.
func TestAddQueryIsFrozen(t *testing.T) {
	const want = "nocopy=true&pin=false&cid-version=1&raw-leaves=true&chunker=size-1048576&wrap-with-directory=true&progress=false"
	if got := AddQuery(); got != want {
		t.Fatalf("AddQuery() = %q, want %q", got, want)
	}
	if Chunker != "size-1048576" || ChunkSize != 1<<20 || CIDVersion != 1 || !RawLeaves || !WrapWithDirectory {
		t.Fatalf("frozen parameters changed: chunker=%q size=%d cid=%d raw=%v wrap=%v",
			Chunker, ChunkSize, CIDVersion, RawLeaves, WrapWithDirectory)
	}
}

// The query never asks for a recursive walk of anything and never pins: the
// enroller pins only after it has checked the root.
func TestAddQueryNeverPinsOrRecurses(t *testing.T) {
	q, err := url.ParseQuery(AddQuery())
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("pin") != "false" {
		t.Fatalf("pin = %q, want false", q.Get("pin"))
	}
	if q.Has("recursive") {
		t.Fatal("add query must not carry a recursive flag")
	}
	if q.Get("chunker") != Chunker {
		t.Fatalf("chunker = %q, want %q", q.Get("chunker"), Chunker)
	}
}
