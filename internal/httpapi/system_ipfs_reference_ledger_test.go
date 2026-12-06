package httpapi

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/processheartbeat"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type fakeReferenceLedger struct {
	states    []sqlcgen.CountReferencePinsByStateRow
	budget    []sqlcgen.ReferenceBudgetTodayRow
	err       error
	budgetErr error
}

func (f fakeReferenceLedger) CountReferencePinsByState(_ context.Context, codes []string) ([]sqlcgen.CountReferencePinsByStateRow, error) {
	if !slices.Equal(codes, ipfsreference.PermanentRefusalCodes()) {
		return nil, errors.New("permanent codes not passed")
	}
	return f.states, f.err
}

func (f fakeReferenceLedger) ReferenceBudgetToday(context.Context) ([]sqlcgen.ReferenceBudgetTodayRow, error) {
	return f.budget, f.budgetErr
}

func enrollerFleet(state string) fakeProcessFleet {
	return fakeProcessFleet{rows: []processheartbeat.Process{
		{ProcessID: "h:1", Role: "api", State: "running", SettingsPoll: "ok"},
		{ProcessID: "h:2", Role: processheartbeat.RoleIPFSReferenceEnroller, State: state},
	}}
}

// ledgerComponent wires a healthy settings poller so the fleet judge runs: a
// stale enroller must not reach settings_sync (processheartbeat.Judge).
func ledgerComponent(t *testing.T, on bool, ledger fakeReferenceLedger, fleet fakeProcessFleet) (componentStatus, bool, bool) {
	t.Helper()
	cfg := testConfig()
	cfg.IPFSVerifiedPlayback = on
	srv := ipfsServer(t, cfg, WithReferenceLedgerStatus(ledger), WithProcessFleet(fleet),
		WithSettingsPoller(fakeSettingsSync{last: time.Now()}))
	// Pin ffmpeg as found, like the other /admin/system tests: on a runner
	// without it the ffmpeg component is down and demotes the page.
	srv.lookPath = ffmpegFound
	components, healthy := srv.systemComponents(t.Context())
	// Unreadable heartbeats are settings_sync's own (pre-existing) down.
	if sync := components["settings_sync"]; fleet.err == nil && sync.Status != "ok" {
		t.Errorf("settings_sync = %+v, want ok", sync)
	}
	got, present := components["ipfs_reference_ledger"]
	return got, present, healthy
}

func budget(enrolment, swarm, gateway int64) []sqlcgen.ReferenceBudgetTodayRow {
	return []sqlcgen.ReferenceBudgetTodayRow{
		{Consumer: "enrolment", Bytes: enrolment}, {Consumer: "gateway", Bytes: gateway}, {Consumer: "swarm", Bytes: swarm}}
}

const capBytes = int64(25 << 30) // the default ipfs_reference_daily_budget_bytes

func TestReferenceLedgerComponentAbsentWhenFeatureOff(t *testing.T) {
	if _, present, _ := ledgerComponent(t, false, fakeReferenceLedger{}, enrollerFleet("running")); present {
		t.Fatal("ipfs_reference_ledger appeared with IPFS_VERIFIED_PLAYBACK off")
	}
}

func TestReferenceLedgerComponentCountsByState(t *testing.T) {
	got, _, healthy := ledgerComponent(t, true, fakeReferenceLedger{
		states: []sqlcgen.CountReferencePinsByStateRow{{State: "pinned", Pins: 12}, {State: "enrolling", Pins: 2}, {State: "withdrawn", Pins: 3}},
		budget: budget(100, 0, 7),
	}, enrollerFleet("running"))
	if got.Status != "ok" || !healthy || got.Detail["reason"] != "" {
		t.Fatalf("got %+v healthy=%v, want ok with no reason", got, healthy)
	}
	for k, v := range map[string]string{
		"pins_pinned": "12", "pins_enrolling": "2", "pins_withdrawn": "3", "pins_withdrawing": "0",
		"pins_failed_retryable": "0", "pins_failed_permanent": "0",
		"enrolment_bytes_today": "100", "swarm_bytes_today": "0", "gateway_bytes_today": "7",
		"daily_cap_bytes": "26843545600", "holdback_days": "7",
	} {
		if got.Detail[k] != v {
			t.Errorf("detail[%s] = %q, want %q", k, got.Detail[k], v)
		}
	}
}

func TestReferenceLedgerComponentVerdicts(t *testing.T) {
	retryable := []sqlcgen.CountReferencePinsByStateRow{{State: "failed", Pins: 1}, {State: "pinned", Pins: 4}}
	permanent := []sqlcgen.CountReferencePinsByStateRow{{State: "failed", Permanent: true, Pins: 2}}
	for _, tc := range []struct {
		name   string
		ledger fakeReferenceLedger
		fleet  fakeProcessFleet
		reason string // "" means ok
	}{
		{"enrolment+swarm at the cap", fakeReferenceLedger{budget: budget(capBytes-10, 10, 0)}, enrollerFleet("running"), "daily_cap_reached"},
		// Owner ruling 2026-12-05, "Cap swarm reads only (Recommended)".
		{"gateway bytes alone never degrade", fakeReferenceLedger{budget: budget(capBytes-1, 0, 10*capBytes)}, enrollerFleet("running"), ""},
		{"retryable failures", fakeReferenceLedger{states: retryable}, enrollerFleet("running"), "failed_retryable"},
		{"permanent failures", fakeReferenceLedger{states: permanent}, enrollerFleet("running"), "failed_permanent"},
		{"a permanent failure does not hide the cap", fakeReferenceLedger{states: permanent, budget: budget(capBytes, 0, 0)}, enrollerFleet("running"), "daily_cap_reached"},
		{"stale enroller", fakeReferenceLedger{}, enrollerFleet("stale"), "enroller_stale"},
		{"stopped enroller", fakeReferenceLedger{}, enrollerFleet("stopped"), "enroller_missing"},
		{"no enroller row", fakeReferenceLedger{}, fakeProcessFleet{rows: []processheartbeat.Process{{Role: "all", State: "running"}}}, "enroller_missing"},
		{"heartbeats unreadable", fakeReferenceLedger{}, fakeProcessFleet{err: errors.New("pool closed")}, "enroller_unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, healthy := ledgerComponent(t, true, tc.ledger, tc.fleet)
			want := "degraded"
			if tc.reason == "" {
				want = "ok"
			}
			if got.Status != want || got.Detail["reason"] != tc.reason {
				t.Fatalf("got %+v, want %s/%q", got, want, tc.reason)
			}
			// Shown, not escalated: a degraded ledger leaves the top line alone,
			// and a stale enroller does not reach settings_sync.
			if tc.fleet.err == nil && !healthy {
				t.Error("a degraded ipfs_reference_ledger demoted the whole page")
			}
		})
	}
}

func TestReferenceLedgerComponentDownWhenUnreadable(t *testing.T) {
	leak := errors.New("dial host=db.internal")
	for name, ledger := range map[string]fakeReferenceLedger{
		"ledger":             {err: leak},
		"budget table alone": {states: []sqlcgen.CountReferencePinsByStateRow{{State: "pinned", Pins: 1}}, budgetErr: leak},
	} {
		t.Run(name, func(t *testing.T) {
			got, _, healthy := ledgerComponent(t, true, ledger, enrollerFleet("running"))
			if got.Status != "down" || healthy || strings.Contains(got.Error, "db.internal") || got.Detail != nil {
				t.Fatalf("got %+v healthy=%v, want down, a demoted page and no driver text", got, healthy)
			}
		})
	}
}
