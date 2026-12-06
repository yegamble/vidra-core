package httpapi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/processheartbeat"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type fakeReferenceLedger struct {
	states []sqlcgen.CountReferencePinsByStateRow
	budget []sqlcgen.ReferenceBudgetTodayRow
	err    error
}

func (f fakeReferenceLedger) CountReferencePinsByState(context.Context) ([]sqlcgen.CountReferencePinsByStateRow, error) {
	return f.states, f.err
}

func (f fakeReferenceLedger) ReferenceBudgetToday(context.Context) ([]sqlcgen.ReferenceBudgetTodayRow, error) {
	return f.budget, f.err
}

func enrollerFleet(state string) fakeProcessFleet {
	return fakeProcessFleet{rows: []processheartbeat.Process{
		{ProcessID: "h:1", Role: "api", State: "running", SettingsPoll: "ok"},
		{ProcessID: "h:2", Role: processheartbeat.RoleIPFSReferenceEnroller, State: state},
	}}
}

func ledgerComponent(t *testing.T, on bool, ledger fakeReferenceLedger, fleet fakeProcessFleet) (componentStatus, bool, bool) {
	t.Helper()
	cfg := testConfig()
	cfg.IPFSVerifiedPlayback = on
	srv := ipfsServer(t, cfg, WithReferenceLedgerStatus(ledger), WithProcessFleet(fleet))
	components, healthy := srv.systemComponents(t.Context())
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
		"pins_pinned": "12", "pins_enrolling": "2", "pins_withdrawn": "3", "pins_withdrawing": "0", "pins_failed": "0",
		"enrolment_bytes_today": "100", "swarm_bytes_today": "0", "gateway_bytes_today": "7",
		"daily_cap_bytes": "26843545600", "holdback_days": "7",
	} {
		if got.Detail[k] != v {
			t.Errorf("detail[%s] = %q, want %q", k, got.Detail[k], v)
		}
	}
}

func TestReferenceLedgerComponentVerdicts(t *testing.T) {
	failed := []sqlcgen.CountReferencePinsByStateRow{{State: "failed", Pins: 1}, {State: "pinned", Pins: 4}}
	for _, tc := range []struct {
		name   string
		ledger fakeReferenceLedger
		fleet  fakeProcessFleet
		reason string // "" means ok
	}{
		{"enrolment+swarm at the cap", fakeReferenceLedger{budget: budget(capBytes-10, 10, 0)}, enrollerFleet("running"), "daily_cap_reached"},
		// Owner ruling 2026-12-05, "Cap swarm reads only (Recommended)".
		{"gateway bytes alone never degrade", fakeReferenceLedger{budget: budget(capBytes-1, 0, 10*capBytes)}, enrollerFleet("running"), ""},
		{"failed rows", fakeReferenceLedger{states: failed}, enrollerFleet("running"), "failed_pins"},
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
			// Shown, not escalated: a degraded ledger leaves the top line alone.
			if !healthy {
				t.Error("a degraded ipfs_reference_ledger demoted the whole page")
			}
		})
	}
}

func TestReferenceLedgerComponentDownWhenUnreadable(t *testing.T) {
	got, _, healthy := ledgerComponent(t, true, fakeReferenceLedger{err: errors.New("dial host=db.internal")}, enrollerFleet("running"))
	if got.Status != "down" || healthy || strings.Contains(got.Error, "db.internal") {
		t.Fatalf("got %+v healthy=%v, want down, a demoted page and no driver text", got, healthy)
	}
}
