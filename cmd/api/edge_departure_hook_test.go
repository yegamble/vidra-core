package main

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

type recordingEdgeServer struct{ snapshots, purges int }

func (r *recordingEdgeServer) VideoEdgeDeparture(context.Context, uuid.UUID) func() {
	r.snapshots++
	return func() { r.purges++ }
}

type recordingAssetPurger struct{ calls []string }

func (r *recordingAssetPurger) PurgeReplacedAsset(_ context.Context, _ uuid.UUID, kind, replacedVersion string) {
	r.calls = append(r.calls, kind+"@"+replacedVersion)
}

// A worker-only process has no HTTP server, and it is the process that
// finalizes a chunked upload when the roles are split. The poster and the
// storyboard must still be invalidated there — and the poster by the version
// it had BEFORE the change, because that is the URL an edge is holding.
func TestEdgeDepartureHookWithoutAServerPurgesPosterAndStoryboard(t *testing.T) {
	versions := []string{"before", "older"}
	purger := &recordingAssetPurger{}
	hook := edgeDepartureHook(
		func() edgeDepartureServer { return nil },
		func(context.Context, uuid.UUID) []string { return versions },
		purger)

	purge := hook(context.Background(), uuid.New())
	if len(purger.calls) != 0 {
		t.Fatalf("purged %v before the change landed", purger.calls)
	}
	versions = []string{"after"} // the pipeline regenerates the poster in between
	purge()

	want := []string{"thumbnail@before", "thumbnail@older", "storyboard@"}
	if !reflect.DeepEqual(purger.calls, want) {
		t.Fatalf("purged %v, want %v", purger.calls, want)
	}
}

// With a server the whole-video snapshot is the answer, and the narrow
// fallback must not also fire: it would spend purge calls on URLs the snapshot
// already names.
func TestEdgeDepartureHookWithAServerDelegates(t *testing.T) {
	server := &recordingEdgeServer{}
	purger := &recordingAssetPurger{}
	hook := edgeDepartureHook(
		func() edgeDepartureServer { return server },
		func(context.Context, uuid.UUID) []string {
			t.Error("read the poster versions although the server takes its own snapshot")
			return nil
		},
		purger)

	purge := hook(context.Background(), uuid.New())
	if server.snapshots != 1 || server.purges != 0 {
		t.Fatalf("after the snapshot: snapshots=%d purges=%d, want 1 and 0", server.snapshots, server.purges)
	}
	purge()
	if server.purges != 1 || len(purger.calls) != 0 {
		t.Fatalf("purges=%d fallback=%v, want 1 and none", server.purges, purger.calls)
	}
}

// A video with no poster version still has its bare poster URL to purge.
func TestEdgeDepartureHookWithoutVersionsStillPurgesTheBarePoster(t *testing.T) {
	purger := &recordingAssetPurger{}
	hook := edgeDepartureHook(
		func() edgeDepartureServer { return nil },
		func(context.Context, uuid.UUID) []string { return nil },
		purger)
	hook(context.Background(), uuid.New())()
	if want := []string{"thumbnail@", "storyboard@"}; !reflect.DeepEqual(purger.calls, want) {
		t.Fatalf("purged %v, want %v", purger.calls, want)
	}
}
