//go:build integration

// Fence for migration 0194's ipfs_public_reference_videos: the view is the gate
// for publishing a video's HLS to the public IPFS network by reference, and
// that publication cannot be taken back. So the view must never admit a video
// the API itself refuses to an anonymous caller. Every seeded row is asked both
// questions — "is it in the view?" over the real database, and "does an
// anonymous GET of its HLS master playlist answer 200?" through the real router
// and handler — under every value of the setting that moves the anonymous gate.
// The view may be STRICTER than the gate; those rows are logged, not failed.
// The enroller's candidates query (0201 hold-back) is held to the same fence,
// and so is the playback session's ipfs_verified: every case is given a
// still-pinned ledger row (as if the withdrawal sweep had not run yet), and an
// anonymous session may name its root only where the gate serves the video.
//
// Run with:
//
//	DATABASE_URL=postgres://vidra:vidra@localhost:5432/vidra?sslmode=disable \
//	go test -tags=integration ./internal/httpapi/ -run TestIPFSReferenceViewNeverWiderThanAnonymousGate
package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/channel"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/moderation"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/transcode"
	"github.com/vidra/vidra-core/internal/video"
)

// refParityCase is one seeded video. The zero value of every field after the
// first block is the view's "admitted" shape, so a case names only what it varies.
type refParityCase struct {
	privacy, state         string
	sensitive              bool
	flags                  []string
	password, drm, blocked bool
	owner                  string // "" (active), inactive, unlisted, deleted, banned
	generation             int32  // transcode_generation; 0 is a real value, so set explicitly
	key                    string // native, stale, legacy, imported
	playlist               string // ready, pending, failed, none
	format                 string // hls-ts, cmaf
}

func (c refParityCase) name() string {
	return fmt.Sprintf("privacy=%s state=%s sensitive=%v flags=%v password=%v drm=%v blocked=%v owner=%q gen=%d key=%s playlist=%s format=%s",
		c.privacy, c.state, c.sensitive, c.flags, c.password, c.drm, c.blocked, c.owner, c.generation, c.key, c.playlist, c.format)
}

func refParityCases() []refParityCase {
	base := refParityCase{privacy: "public", state: "published", generation: 1, key: "native", playlist: "ready", format: "hls-ts"}
	with := func(f func(*refParityCase)) refParityCase { c := base; f(&c); return c }
	cases := []refParityCase{base} // cases[0] is the admitted shape, by construction
	// Every privacy x every state x sensitive on/off: the anonymous gate's own axes.
	for _, p := range []string{"public", "unlisted", "private", "password", video.PrivacyInternal} {
		for _, s := range []string{"draft", "processing", "scheduled", "quarantined", "transcoding", "published", "failed"} {
			for _, sens := range []bool{false, true} {
				cases = append(cases, with(func(c *refParityCase) { c.privacy, c.state, c.sensitive = p, s, sens }))
			}
		}
	}
	// One factor at a time off the admitted shape: every other clause of the view.
	cases = append(cases,
		with(func(c *refParityCase) { c.flags = []string{"violent"} }),
		with(func(c *refParityCase) { c.flags, c.sensitive = []string{"sex", "shocking"}, true }),
		with(func(c *refParityCase) { c.password = true }),
		with(func(c *refParityCase) { c.password, c.privacy = true, "password" }),
		with(func(c *refParityCase) { c.drm = true }),
		with(func(c *refParityCase) { c.blocked = true }),
		with(func(c *refParityCase) { c.owner = "inactive" }),
		with(func(c *refParityCase) { c.owner = "unlisted" }),
		with(func(c *refParityCase) { c.owner = "deleted" }),
		with(func(c *refParityCase) { c.owner = "banned" }),
		with(func(c *refParityCase) { c.generation = 0 }),
		with(func(c *refParityCase) { c.generation = 0; c.key = "legacy" }),
		with(func(c *refParityCase) { c.generation = 3 }),
		with(func(c *refParityCase) { c.generation = 3; c.key = "stale" }),
		with(func(c *refParityCase) { c.key = "legacy" }),
		with(func(c *refParityCase) { c.key = "imported" }),
		with(func(c *refParityCase) { c.generation = 0; c.key = "imported" }),
		with(func(c *refParityCase) { c.format = "cmaf" }),
		with(func(c *refParityCase) { c.playlist = "pending" }),
		with(func(c *refParityCase) { c.playlist = "failed" }),
		with(func(c *refParityCase) { c.playlist = "none" }),
	)
	return cases
}

func refParityMasterKey(c refParityCase, id uuid.UUID) string {
	switch c.key {
	case "stale":
		return fmt.Sprintf("%s/r%d/master.m3u8", media.HLSKeyPrefix(id), c.generation-1)
	case "legacy":
		return media.HLSKeyPrefix(id) + "/master.m3u8"
	case "imported":
		return "streaming-playlists/hls/" + id.String() + "/master.m3u8"
	}
	return fmt.Sprintf("%s/r%d/master.m3u8", media.HLSKeyPrefix(id), c.generation)
}

func TestIPFSReferenceViewNeverWiderThanAnonymousGate(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}

	// One owner (and channel) per owner state. Deleting the users cascades to
	// every channel, video and side-table row seeded below.
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	channels := map[string]uuid.UUID{}
	for _, state := range []string{"", "inactive", "unlisted", "deleted", "banned"} {
		name := fmt.Sprintf("rp%s%s", suffix, state)
		var userID, channelID uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, is_active, unlisted, deleted_at)
			VALUES ($1, $1 || '@example.test', 'x', $2, $3, CASE WHEN $4 THEN now() END) RETURNING id`,
			name, state != "inactive", state == "unlisted", state == "deleted").Scan(&userID); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		t.Cleanup(func() {
			if _, err := st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID); err != nil {
				t.Errorf("cleanup user: %v", err)
			}
		})
		if state == "banned" {
			exec(`INSERT INTO user_bans (user_id, reason) VALUES ($1, 'parity test')`, userID)
		}
		if err := st.Pool.QueryRow(ctx, `INSERT INTO channels (owner_id, handle, display_name) VALUES ($1, $2, $2) RETURNING id`,
			userID, "c"+name).Scan(&channelID); err != nil {
			t.Fatalf("seed channel: %v", err)
		}
		channels[state] = channelID
	}

	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cases := refParityCases()
	ids := make([]uuid.UUID, len(cases))
	for i, c := range cases {
		flags := c.flags
		if flags == nil {
			flags = []string{}
		}
		if err := st.Pool.QueryRow(ctx, `INSERT INTO videos (channel_id, title, privacy, state, is_sensitive, sensitive_flags, transcode_generation)
			VALUES ($1, 'parity', $2, $3, $4, $5, $6) RETURNING id`,
			channels[c.owner], c.privacy, c.state, c.sensitive, flags, c.generation).Scan(&ids[i]); err != nil {
			t.Fatalf("seed video %s: %v", c.name(), err)
		}
		id := ids[i]
		if c.password {
			exec(`INSERT INTO video_passwords (video_id, password_hash) VALUES ($1, 'x')`, id)
		}
		if c.drm {
			exec(`INSERT INTO video_drm_keys (video_id, key_id, content_key_sealed) VALUES ($1, gen_random_uuid(), 'x')`, id)
		}
		if c.blocked {
			exec(`INSERT INTO video_blocks (video_id, reason) VALUES ($1, 'parity test')`, id)
		}
		if c.playlist != "none" {
			key := refParityMasterKey(c, id)
			exec(`INSERT INTO streaming_playlists (video_id, master_key, state, format) VALUES ($1, $2, $3, $4)`, id, key, c.playlist, c.format)
			if _, err := blobs.Put(ctx, key, strings.NewReader("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n240p/playlist.m3u8\n")); err != nil {
				t.Fatalf("seed master playlist: %v", err)
			}
		}
	}

	admitted := map[uuid.UUID]bool{}
	rows, err := st.Pool.Query(ctx, `SELECT video_id FROM ipfs_public_reference_videos WHERE video_id = ANY($1)`, ids)
	if err != nil {
		t.Fatalf("read view: %v", err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		admitted[id] = true
	}
	if rows.Close(); rows.Err() != nil {
		t.Fatalf("read view: %v", rows.Err())
	}
	// Not vacuous: the admitted shape must be in the view (and, below, served),
	// or every assertion would pass by the view or the gate admitting nothing.
	if !admitted[ids[0]] {
		t.Fatalf("the admitted shape %s is not in the view; the fixture no longer exercises it", cases[0].name())
	}

	q := st.Queries()
	// The enroller's candidates (0201 hold-back) must be a subset of the view,
	// and so, below, of what the anonymous gate serves. K=0 is the widest the
	// hold-back can be.
	candidate := map[uuid.UUID]bool{}
	cands, err := q.ListReferenceEnrolmentCandidates(ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{HoldbackDays: 0, Lim: 100000})
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	for _, c := range cands {
		candidate[c.VideoID] = true
	}
	if !candidate[ids[0]] {
		t.Fatalf("the admitted shape %s is not a candidate at K=0; the fixture no longer exercises the candidates query", cases[0].name())
	}
	for i, id := range ids {
		if candidate[id] && !admitted[id] {
			t.Errorf("a CANDIDATE outside the view: %s", cases[i].name())
		}
	}
	// A pinned ledger row for every case, seeded after the candidates check
	// (a live row takes a video out of the candidates). No FK: clean up by id.
	t.Cleanup(func() {
		if _, err := st.Pool.Exec(context.Background(), `DELETE FROM ipfs_reference_pins WHERE video_id = ANY($1)`, ids); err != nil {
			t.Errorf("cleanup ledger: %v", err)
		}
	})
	for i, c := range cases {
		exec(`INSERT INTO ipfs_reference_pins (video_id, master_key, state, root_cid, chunker, chunk_size,
			cid_version, raw_leaves, wrap_with_directory, enrolled_at)
			VALUES ($1, $2, 'pinned', $3, $4, $5, $6, $7, $8, now())`,
			ids[i], refParityMasterKey(c, ids[i]), testVerifiedRoot, ipfsreference.Chunker, ipfsreference.ChunkSize,
			ipfsreference.CIDVersion, ipfsreference.RawLeaves, ipfsreference.WrapWithDirectory)
	}
	verified := func(srv *Server, id uuid.UUID) bool {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/videos/"+id.String()+"/playback-session", nil))
		return rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"ipfs_verified"`)
	}

	for _, access := range []string{instancesettings.SensitiveAnonymousAccessOpen, instancesettings.SensitiveAnonymousAccessSignIn} {
		cfg := testConfig()
		cfg.IPFSVerifiedPlayback = true
		settings := instancesettings.NewService(newInstanceSettingsFakeRepo(), settingsDefaultsFromConfig(cfg))
		if err := settings.Apply(ctx, map[string]instancesettings.Update{
			instancesettings.KeySensitiveAnonymousAccess: {Value: access},
		}, uuid.Nil); err != nil {
			t.Fatalf("apply %s: %v", access, err)
		}
		srv := New(cfg, st, nil,
			WithChannelService(channel.NewService(q)), // the video routes mount only with it
			WithVideoService(video.NewService(q, blobs)),
			WithModerationService(moderation.NewService(q)),
			WithTranscodeService(transcode.NewService(q, nil)),
			WithMediaStorage(blobs),
			WithSettingsService(settings),
			WithReferencePins(q),
		)
		var stricter []string
		for i, c := range cases {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/videos/"+ids[i].String()+"/hls/master.m3u8", nil))
			switch rec.Code {
			case http.StatusOK, http.StatusUnauthorized, http.StatusNotFound:
			default:
				t.Fatalf("[%s] %s: anonymous master = %d, want 200/401/404; body=%s", access, c.name(), rec.Code, rec.Body.String())
			}
			allowed := rec.Code == http.StatusOK
			if i == 0 && !allowed {
				t.Fatalf("[%s] the admitted shape is refused (%d); the harness is not reaching the gate: %s", access, rec.Code, rec.Body.String())
			}
			offered := verified(srv, ids[i])
			if i == 0 && !offered {
				t.Fatalf("[%s] the admitted shape gets no ipfs_verified; the session assertions below would be vacuous", access)
			}
			if offered && (!allowed || !admitted[ids[i]]) {
				t.Errorf("[sensitive_anonymous_access=%s] session OFFERS ipfs_verified but gate=%d view=%v: %s", access, rec.Code, admitted[ids[i]], c.name())
			}
			switch {
			case candidate[ids[i]] && !allowed:
				t.Errorf("[sensitive_anonymous_access=%s] enrolment CANDIDATE but the anonymous gate REFUSES (%d): %s", access, rec.Code, c.name())
			case admitted[ids[i]] && !allowed:
				t.Errorf("[sensitive_anonymous_access=%s] view ADMITS but the anonymous gate REFUSES (%d): %s", access, rec.Code, c.name())
			case allowed && !admitted[ids[i]]:
				stricter = append(stricter, c.name())
			}
		}
		t.Logf("[sensitive_anonymous_access=%s] %d cases the anonymous gate allows and the view excludes (permitted):", access, len(stricter))
		for _, s := range stricter {
			t.Logf("  gate-allows/view-excludes: %s", s)
		}
		if access == instancesettings.SensitiveAnonymousAccessOpen {
			assertLedgerRowGatesSession(t, st, func() bool { return verified(srv, ids[0]) }, ids[0])
		}
	}
}

// assertLedgerRowGatesSession walks the admitted video's ledger row through
// every state but pinned, a stale generation and non-frozen add parameters, and
// requires the session to drop ipfs_verified for each — proving the SQL's own
// filters, not only the handler's re-check — then restores it and requires the
// field back.
func assertLedgerRowGatesSession(t *testing.T, st *store.Store, offered func() bool, id uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	restore := `UPDATE ipfs_reference_pins SET state = 'pinned', root_cid = $2, master_key = $3,
		chunker = $4, chunk_size = $5, withdrawal_started_at = NULL, withdrawn_at = NULL, enrolled_at = now()
		WHERE video_id = $1`
	var key string
	if err := st.Pool.QueryRow(ctx, `SELECT master_key FROM ipfs_reference_pins WHERE video_id = $1`, id).Scan(&key); err != nil {
		t.Fatalf("read ledger row: %v", err)
	}
	for _, mutation := range []string{
		`UPDATE ipfs_reference_pins SET state = 'enrolling' WHERE video_id = $1`,
		`UPDATE ipfs_reference_pins SET state = 'withdrawing', withdrawal_started_at = now() WHERE video_id = $1`,
		`UPDATE ipfs_reference_pins SET state = 'withdrawn', withdrawal_started_at = now(), withdrawn_at = now() WHERE video_id = $1`,
		`UPDATE ipfs_reference_pins SET state = 'failed', root_cid = NULL WHERE video_id = $1`,
		`UPDATE ipfs_reference_pins SET master_key = replace(master_key, '/r1/', '/r0/') WHERE video_id = $1`,
		`UPDATE ipfs_reference_pins SET chunker = 'size-262144', chunk_size = 262144 WHERE video_id = $1`,
	} {
		if _, err := st.Pool.Exec(ctx, mutation, id); err != nil {
			t.Fatalf("%s: %v", mutation, err)
		}
		if offered() {
			t.Errorf("session offers ipfs_verified after %s", mutation)
		}
		if _, err := st.Pool.Exec(ctx, restore, id, testVerifiedRoot, key, ipfsreference.Chunker, ipfsreference.ChunkSize); err != nil {
			t.Fatalf("restore ledger row: %v", err)
		}
		if !offered() {
			t.Fatalf("restored ledger row is not offered; the mutation checks are vacuous")
		}
	}
}
