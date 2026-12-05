//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// TestIPFSReferenceLedger pins the three things later PRs rely on: the origin
// approves an object only while its video is still in the 0194 eligibility view
// and its pin is live; the add parameters a root was made with are recorded;
// and the daily budget counter adds rather than overwrites.
func TestIPFSReferenceLedger(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	q := st.Queries()

	_, channelID := seedOwnerChannel(ctx, t, st, "ipfsref")
	var videoID uuid.UUID
	if err := st.Pool.QueryRow(ctx, `INSERT INTO videos (channel_id, title, privacy, state, transcode_generation)
		VALUES ($1, 'ref', 'public', 'published', 1) RETURNING id`, channelID).Scan(&videoID); err != nil {
		t.Fatal(err)
	}
	masterKey := "streaming-playlists/" + videoID.String() + "/r1/master.m3u8"
	if _, err := st.Pool.Exec(ctx, `INSERT INTO streaming_playlists (video_id, master_key, state, format)
		VALUES ($1, $2, 'ready', 'cmaf')`, videoID, masterKey); err != nil {
		t.Fatal(err)
	}
	// No FK to videos, so the user cascade does not reach the ledger.
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM ipfs_reference_pins WHERE video_id = $1`, videoID)
	})

	params := sqlcgen.InsertReferencePinParams{VideoID: videoID, MasterKey: masterKey,
		Chunker: "size-1048576", ChunkSize: 1 << 20, CidVersion: 1, RawLeaves: true, WrapWithDirectory: true}
	pin, err := q.InsertReferencePin(ctx, params)
	if err != nil {
		t.Fatalf("insert pin: %v", err)
	}
	if pin.State != "enrolling" || pin.Chunker != "size-1048576" || pin.ChunkSize != 1<<20 {
		t.Fatalf("pin = %+v", pin)
	}
	if _, err := q.InsertReferencePin(ctx, params); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("duplicate insert err = %v, want ErrNoRows", err)
	}
	oid := "oid-" + uuid.NewString()
	n, err := q.InsertReferenceObject(ctx, sqlcgen.InsertReferenceObjectParams{Oid: oid, PinID: pin.ID,
		RelPath: "master.m3u8", ObjectKey: masterKey, Size: 42, Sha256: sha256Zero})
	if err != nil || n != 1 {
		t.Fatalf("insert object n=%d err=%v", n, err)
	}

	approved := func() bool {
		t.Helper()
		_, err := q.ReferenceObjectApproval(ctx, oid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		return err == nil
	}
	if !approved() {
		t.Fatal("an enrolling pin of an eligible video was not approved")
	}

	// Leaving the eligibility view revokes approval at once, before any sweep.
	if _, err := st.Pool.Exec(ctx, `UPDATE videos SET privacy = 'private' WHERE id = $1`, videoID); err != nil {
		t.Fatal(err)
	}
	if approved() {
		t.Fatal("approved an object of a video that left ipfs_public_reference_videos")
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE videos SET privacy = 'public' WHERE id = $1`, videoID); err != nil {
		t.Fatal(err)
	}

	// The state change is compare-and-set: a stale writer moves nothing.
	set := func(from, to string) int64 {
		t.Helper()
		n, err := q.SetReferencePinState(ctx, sqlcgen.SetReferencePinStateParams{ID: pin.ID, FromState: from, ToState: to})
		if err != nil {
			t.Fatalf("%s -> %s: %v", from, to, err)
		}
		return n
	}
	if set("pinned", "withdrawing") != 0 {
		t.Fatal("a transition from a state the row is not in was applied")
	}
	if n, err := q.MarkReferencePinPinned(ctx, sqlcgen.MarkReferencePinPinnedParams{ID: pin.ID,
		RootCid: "bafyroot", Bytes: 42, Objects: 1}); err != nil || n != 1 {
		t.Fatalf("mark pinned n=%d err=%v", n, err)
	}
	got, err := q.PinnedReferenceForVideo(ctx, sqlcgen.PinnedReferenceForVideoParams{VideoID: videoID, MasterKey: masterKey})
	if err != nil || got.RootCid == nil || *got.RootCid != "bafyroot" {
		t.Fatalf("pinned lookup = %+v err=%v", got, err)
	}

	// A withdrawal in progress (blocks not yet removed) is its own state and is
	// already refused, as is a finished one.
	if set("pinned", "withdrawing") != 1 || approved() {
		t.Fatal("a withdrawing pin is still approved")
	}
	if _, err := q.PinnedReferenceForVideo(ctx, sqlcgen.PinnedReferenceForVideoParams{VideoID: videoID, MasterKey: masterKey}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("withdrawing pin still offered for playback: %v", err)
	}
	withdrawing, err := q.ListReferencePinsByState(ctx, sqlcgen.ListReferencePinsByStateParams{State: "withdrawing", Lim: 1000})
	if err != nil || !containsPin(withdrawing, pin.ID) {
		t.Fatalf("withdrawing list err=%v", err)
	}
	if set("withdrawing", "withdrawn") != 1 || approved() {
		t.Fatal("a withdrawn pin is still approved")
	}
	// A finished row is re-armed under the parameters given now, not kept stale.
	rearm := params
	rearm.Chunker, rearm.ChunkSize = "size-262144", 262144
	if again, err := q.InsertReferencePin(ctx, rearm); err != nil || again.ID != pin.ID ||
		again.State != "enrolling" || again.ChunkSize != 262144 || again.RootCid != nil || again.WithdrawnAt.Valid {
		t.Fatalf("re-arm = %+v err=%v", again, err)
	}

	// Recorded parameters: the chunk size must agree with the chunker string.
	bad := params
	bad.MasterKey, bad.ChunkSize = masterKey+".other", 262144
	if _, err := q.InsertReferencePin(ctx, bad); err == nil {
		t.Fatal("a chunker/chunk_size disagreement was recorded")
	}

	// The budget counter is shared and cumulative.
	add := func(consumer string, b int64) int64 {
		t.Helper()
		total, err := q.AddReferenceBudgetBytes(ctx, sqlcgen.AddReferenceBudgetBytesParams{Consumer: consumer, Bytes: b})
		if err != nil {
			t.Fatal(err)
		}
		return total
	}
	before := add("enrolment", 0)
	if add("enrolment", 10) != before+10 || add("enrolment", 5) != before+15 {
		t.Fatal("the budget upsert did not add")
	}
	today, err := q.ReferenceBudgetToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range today {
		if r.Consumer == "enrolment" && r.Bytes != before+15 {
			t.Fatalf("today enrolment = %d, want %d", r.Bytes, before+15)
		}
	}
}

const sha256Zero = "0000000000000000000000000000000000000000000000000000000000000000"

func containsPin(rows []sqlcgen.IpfsReferencePin, id int64) bool {
	for _, r := range rows {
		if r.ID == id {
			return true
		}
	}
	return false
}
