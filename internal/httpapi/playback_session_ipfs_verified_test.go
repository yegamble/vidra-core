package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// testVerifiedRoot is a syntactically valid sha2-256 dag-pb CIDv1: what the
// reference node returns for a wrapped playback tree.
const testVerifiedRoot = "bafybeifwdekoqkyq7ckex26dbtejaxmbvzfwbfdkuokbmahbvnhupx7zjy"

// fakeReferencePins stands in for the ledger read. It returns the stored row
// for a video WHATEVER master key is asked for, and whatever its state, so the
// handler's own checks (generation, state, parameters) are what these tests
// exercise; the SQL's WHERE and its join to the eligibility view are proven
// against Postgres in TestIPFSReferenceViewNeverWiderThanAnonymousGate.
type fakeReferencePins struct {
	rows  map[uuid.UUID]sqlcgen.IpfsReferencePin
	err   error
	calls int
	// budget is the time the caller left the read, from its context deadline.
	budget time.Duration
}

func (f *fakeReferencePins) PinnedReferenceForVideo(ctx context.Context, arg sqlcgen.PinnedReferenceForVideoParams) (sqlcgen.IpfsReferencePin, error) {
	f.calls++
	if dl, ok := ctx.Deadline(); ok {
		f.budget = time.Until(dl)
	}
	if f.err != nil {
		return sqlcgen.IpfsReferencePin{}, f.err
	}
	row, ok := f.rows[arg.VideoID]
	if !ok {
		return sqlcgen.IpfsReferencePin{}, pgx.ErrNoRows
	}
	return row, nil
}

// pinnedRow is a ledger row in state pinned under the frozen add parameters.
func pinnedRow(id uuid.UUID, masterKey string) sqlcgen.IpfsReferencePin {
	root := testVerifiedRoot
	return sqlcgen.IpfsReferencePin{
		VideoID: id, MasterKey: masterKey, State: "pinned", RootCid: &root,
		Chunker: ipfsreference.Chunker, ChunkSize: ipfsreference.ChunkSize,
		CidVersion: ipfsreference.CIDVersion, RawLeaves: ipfsreference.RawLeaves,
		WrapWithDirectory: ipfsreference.WrapWithDirectory,
		EnrolledAt:        pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
}

// verifiedEnv is a public video with a ready tree and a pinned ledger row for
// exactly the generation the session serves.
func verifiedEnv(t *testing.T, on bool) (playbackSessionEnv, string, *fakeReferencePins) {
	t.Helper()
	env := newPlaybackSessionEnv(t)
	id := createPublishedVideo(t, env.srv, env.owner, "ada", `{"title":"Clip","privacy":"public"}`)
	seedReadyHLS(t, env.tc, env.blobs, id)
	vid := uuid.MustParse(id)
	pins := &fakeReferencePins{rows: map[uuid.UUID]sqlcgen.IpfsReferencePin{vid: pinnedRow(vid, env.tc.playlists[vid].MasterKey)}}
	env.srv.referencePins = pins
	env.srv.cfg.IPFSVerifiedPlayback = on
	return env, id, pins
}

// sessionFields decodes a session body to its raw fields, dropping the
// per-request session id so two sessions can be compared byte for byte.
func sessionFields(t *testing.T, body string) map[string]string {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("decode session: %v; body=%s", err, body)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if k != "session_id" {
			out[k] = string(v)
		}
	}
	return out
}

func openSession(t *testing.T, srv *Server, id, bearer, pt string) map[string]string {
	t.Helper()
	rec := postPlaybackSession(srv, id, bearer, pt)
	if rec.Code != http.StatusOK {
		t.Fatalf("session = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	return sessionFields(t, rec.Body.String())
}

// TestPlaybackSessionIPFSVerifiedShape: env on and a pinned row for the served
// generation give exactly {root_cid, path, gateway_path}, and every other
// field is byte-identical to the same session with the feature off.
func TestPlaybackSessionIPFSVerifiedShape(t *testing.T) {
	env, id, pins := verifiedEnv(t, true)
	on := openSession(t, env.srv, id, "", "")
	if pins.calls != 1 || pins.budget <= 0 || pins.budget > referenceLedgerTimeout {
		t.Fatalf("ledger reads = %d with budget %v; want one read bounded by %v", pins.calls, pins.budget, referenceLedgerTimeout)
	}
	want := `{"root_cid":"` + testVerifiedRoot + `","path":"master.m3u8","gateway_path":"/ipfs/` + testVerifiedRoot + `/master.m3u8"}`
	if got := on["ipfs_verified"]; got != want {
		t.Fatalf("ipfs_verified = %s, want %s", got, want)
	}
	env.srv.cfg.IPFSVerifiedPlayback = false
	off := openSession(t, env.srv, id, "", "")
	delete(on, "ipfs_verified")
	if len(on) != len(off) {
		t.Fatalf("fields with feature on = %v, off = %v", on, off)
	}
	for k, v := range off {
		if on[k] != v {
			t.Fatalf("field %s changed by the feature: on=%s off=%s", k, on[k], v)
		}
	}
}

// TestPlaybackSessionIPFSVerifiedOffIsUnchanged: with the env off, a pinned
// row changes nothing at all — not even a ledger read — for every fixture the
// default-contract test covers.
func TestPlaybackSessionIPFSVerifiedOffIsUnchanged(t *testing.T) {
	for _, withRow := range []bool{false, true} {
		env, id, pins := verifiedEnv(t, false)
		if !withRow {
			env.srv.referencePins = nil
		}
		got := openSession(t, env.srv, id, "", "")
		if _, ok := got["ipfs_verified"]; ok {
			t.Fatalf("env off (row wired=%v) carries ipfs_verified: %v", withRow, got)
		}
		if pins.calls != 0 {
			t.Fatalf("env off read the ledger %d times; the session path must not query it", pins.calls)
		}
		if _, ok := got["ipfs_hls_url"]; ok {
			t.Fatalf("ipfs_hls_url appeared: %v", got)
		}
	}
}

// TestPlaybackSessionIPFSVerifiedAbsent: every way the row or the request can
// fail to qualify leaves the field out, plays as today (200, same ipfs_hls_url,
// same authoritative URL), and never fails the session.
func TestPlaybackSessionIPFSVerifiedAbsent(t *testing.T) {
	mutate := func(f func(*sqlcgen.IpfsReferencePin)) func(t *testing.T, env playbackSessionEnv, id string, pins *fakeReferencePins) (string, string) {
		return func(_ *testing.T, _ playbackSessionEnv, id string, pins *fakeReferencePins) (string, string) {
			vid := uuid.MustParse(id)
			row := pins.rows[vid]
			f(&row)
			pins.rows[vid] = row
			return "", ""
		}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, env playbackSessionEnv, id string, pins *fakeReferencePins) (bearer, pt string)
	}{
		{"no ledger row", func(_ *testing.T, _ playbackSessionEnv, _ string, pins *fakeReferencePins) (string, string) {
			pins.rows = map[uuid.UUID]sqlcgen.IpfsReferencePin{}
			return "", ""
		}},
		{"ledger read fails", func(_ *testing.T, _ playbackSessionEnv, _ string, pins *fakeReferencePins) (string, string) {
			pins.err = errors.New("connection refused")
			return "", ""
		}},
		{"ledger read times out", func(_ *testing.T, _ playbackSessionEnv, _ string, pins *fakeReferencePins) (string, string) {
			pins.err = context.DeadlineExceeded
			return "", ""
		}},
		{"state enrolling", mutate(func(r *sqlcgen.IpfsReferencePin) { r.State = "enrolling" })},
		{"state withdrawing", mutate(func(r *sqlcgen.IpfsReferencePin) { r.State = "withdrawing" })},
		{"state withdrawn", mutate(func(r *sqlcgen.IpfsReferencePin) { r.State = "withdrawn" })},
		{"state failed", mutate(func(r *sqlcgen.IpfsReferencePin) { r.State = "failed"; r.RootCid = nil })},
		{"pinned without a root", mutate(func(r *sqlcgen.IpfsReferencePin) { r.RootCid = nil })},
		{"root is not a dag-pb CIDv1", mutate(func(r *sqlcgen.IpfsReferencePin) {
			s := "bafkreifwdekoqkyq7ckex26dbtejaxmbvzfwbfdkuokbmahbvnhupx7zjy"
			r.RootCid = &s
		})},
		{"root carries a path", mutate(func(r *sqlcgen.IpfsReferencePin) { s := testVerifiedRoot + "/../x"; r.RootCid = &s })},
		{"stale generation", mutate(func(r *sqlcgen.IpfsReferencePin) {
			r.MasterKey = "streaming-playlists/" + r.VideoID.String() + "/r1/master.m3u8"
		})},
		{"another video's row", mutate(func(r *sqlcgen.IpfsReferencePin) { r.VideoID = uuid.New() })},
		{"chunker differs from frozen", mutate(func(r *sqlcgen.IpfsReferencePin) { r.Chunker, r.ChunkSize = "size-262144", 262144 })},
		{"cid version differs", mutate(func(r *sqlcgen.IpfsReferencePin) { r.CidVersion = 0 })},
		{"raw leaves differ", mutate(func(r *sqlcgen.IpfsReferencePin) { r.RawLeaves = !ipfsreference.RawLeaves })},
		{"wrap differs", mutate(func(r *sqlcgen.IpfsReferencePin) { r.WrapWithDirectory = !ipfsreference.WrapWithDirectory })},
		// The row lags a privacy change until the withdrawal sweep runs: the
		// session must not be what leaks the root.
		{"owner of a video that went private", func(t *testing.T, env playbackSessionEnv, id string, _ *fakeReferencePins) (string, string) {
			patchPrivacy(t, env, id, "private")
			return env.owner, ""
		}},
		{"video that went unlisted", func(t *testing.T, env playbackSessionEnv, id string, _ *fakeReferencePins) (string, string) {
			patchPrivacy(t, env, id, "unlisted")
			return "", ""
		}},
		{"video that went password-protected", func(t *testing.T, env playbackSessionEnv, id string, _ *fakeReferencePins) (string, string) {
			if rec := postJSONAuth(env.srv, "/api/v1/videos/"+id+"/passwords", `{"password":"hunter2secret"}`, env.owner); rec.Code != http.StatusCreated {
				t.Fatalf("add password = %d; body=%s", rec.Code, rec.Body.String())
			}
			patchPrivacy(t, env, id, "password")
			return "", unlockToken(t, env.srv, id, "hunter2secret")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, id, pins := verifiedEnv(t, true)
			before := openSession(t, env.srv, id, "", "")
			if _, ok := before["ipfs_verified"]; !ok {
				t.Fatalf("fixture does not qualify before the change: %v", before)
			}
			bearer, pt := tc.setup(t, env, id, pins)
			got := openSession(t, env.srv, id, bearer, pt)
			if v, ok := got["ipfs_verified"]; ok {
				t.Fatalf("ipfs_verified = %s, want absent", v)
			}
			if got["authoritative_hls_url"] == "" || got["ipfs_hls_url"] != before["ipfs_hls_url"] {
				t.Fatalf("ordinary playback changed: before=%v after=%v", before, got)
			}
		})
	}
}

// TestPlaybackSessionIPFSVerifiedNotForDRM: protected media never advertises a
// verified copy, whatever the ledger says.
func TestPlaybackSessionIPFSVerifiedNotForDRM(t *testing.T) {
	env := newDRMEnv(t)
	id := createPublishedVideo(t, env.srv, env.owner, "ada", `{"title":"Locked","privacy":"public"}`)
	seedReadyHLS(t, env.tc, env.blobs, id)
	env.protect(t, id)
	vid := uuid.MustParse(id)
	env.srv.referencePins = &fakeReferencePins{rows: map[uuid.UUID]sqlcgen.IpfsReferencePin{vid: pinnedRow(vid, env.tc.playlists[vid].MasterKey)}}
	env.srv.cfg.IPFSVerifiedPlayback = true
	got := openSession(t, env.srv, id, "", "")
	if _, ok := got["drm"]; !ok {
		t.Fatalf("fixture is not DRM-protected: %v", got)
	}
	if v, ok := got["ipfs_verified"]; ok {
		t.Fatalf("DRM session carries ipfs_verified = %s", v)
	}
}

func patchPrivacy(t *testing.T, env playbackSessionEnv, id, privacy string) {
	t.Helper()
	if rec := doJSON(env.srv, http.MethodPatch, "/api/v1/videos/"+id, env.owner, `{"privacy":"`+privacy+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("set privacy=%s = %d; body=%s", privacy, rec.Code, rec.Body.String())
	}
}

// TestPlaybackSessionIPFSVerifiedLedgerWarnings: a ledger that keeps failing
// logs once per interval, not once per session, and reports what it
// suppressed; a request whose own context is done (the client hung up) is
// not a ledger fault and logs nothing.
func TestPlaybackSessionIPFSVerifiedLedgerWarnings(t *testing.T) {
	env, id, pins := verifiedEnv(t, true)
	var logs bytes.Buffer
	env.srv.logger = slog.New(slog.NewTextHandler(&logs, nil))
	vid := uuid.MustParse(id)
	key := env.tc.playlists[vid].MasterKey
	warnings := func() int { return strings.Count(logs.String(), "ipfs_verified: ledger read failed") }

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	pins.err = context.Canceled
	if got := env.srv.sessionIPFSVerified(gone, vid, key); got != nil || warnings() != 0 {
		t.Fatalf("hung-up request: block=%v warnings=%d, want nil and none; logs=%s", got, warnings(), logs.String())
	}

	pins.err = context.DeadlineExceeded
	for range 5 {
		if got := env.srv.sessionIPFSVerified(context.Background(), vid, key); got != nil {
			t.Fatalf("failing ledger offered %v", got)
		}
	}
	if warnings() != 1 {
		t.Fatalf("5 failing sessions logged %d warnings, want 1; logs=%s", warnings(), logs.String())
	}
	env.srv.referenceLedgerWarn.next.Store(0) // the interval has passed
	env.srv.sessionIPFSVerified(context.Background(), vid, key)
	if warnings() != 2 || !strings.Contains(logs.String(), "suppressed=4") {
		t.Fatalf("after the interval: warnings=%d, want 2 with suppressed=4; logs=%s", warnings(), logs.String())
	}
}
