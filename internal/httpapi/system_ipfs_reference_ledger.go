package httpapi

import (
	"context"
	"strconv"
	"time"

	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/processheartbeat"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The `ipfs_reference_ledger` component on GET /admin/system: the verified-IPFS
// ledger (ipfs_reference_pins), today's byte counters (ipfs_reference_budget_days)
// and the enroller's heartbeat. Not `ipfs_reference`: that id is the status-file
// observation of the reference node (system_ipfs_reference.go), and an instance
// may run both. Present only with IPFS_VERIFIED_PLAYBACK on. Counts and byte
// totals only — no video id, root CID, error code or node text reaches the page.

// referenceLedgerStatusReader is the ledger reads the component makes;
// *sqlcgen.Queries satisfies it.
type referenceLedgerStatusReader interface {
	CountReferencePinsByState(ctx context.Context) ([]sqlcgen.CountReferencePinsByStateRow, error)
	ReferenceBudgetToday(ctx context.Context) ([]sqlcgen.ReferenceBudgetTodayRow, error)
}

// WithReferenceLedgerStatus wires the component's ledger reads. It reports
// nothing unless IPFS_VERIFIED_PLAYBACK is also on.
func WithReferenceLedgerStatus(r referenceLedgerStatusReader) Option {
	return func(s *Server) { s.referenceLedgerStatus = r }
}

// referenceDegradedReasons is the closed vocabulary of detail.reason.
var referenceDegradedReasons = map[string]string{
	"enroller_missing":    "No reference enroller is running, so no new videos are being enrolled.",
	"enroller_stale":      "The reference enroller has stopped checking in, so no new videos are being enrolled.",
	"enroller_unverified": "The process heartbeats could not be read, so this page cannot say whether the reference enroller is running.",
	"failed_pins":         "Some reference enrolments failed; each is retried after its retry delay.",
	"daily_cap_reached":   "Today's enrolment and swarm bytes have reached the daily cap; enrolment resumes on the next UTC day.",
}

func (s *Server) referenceLedgerComponent(ctx context.Context) (componentStatus, bool) {
	if s.cfg == nil || !s.cfg.IPFSVerifiedPlayback || s.referenceLedgerStatus == nil {
		return componentStatus{}, false
	}
	rctx, cancel := context.WithTimeout(ctx, systemProbeTimeout)
	defer cancel()
	states, err := s.referenceLedgerStatus.CountReferencePinsByState(rctx)
	var budget []sqlcgen.ReferenceBudgetTodayRow
	if err == nil {
		budget, err = s.referenceLedgerStatus.ReferenceBudgetToday(rctx)
	}
	if err != nil {
		// Never the driver's text: it can name hosts.
		return componentStatus{Status: "down", Error: "The verified IPFS reference ledger could not be read."}, true
	}
	detail := map[string]string{}
	counts := map[string]int64{}
	for _, r := range states {
		counts[r.State] = r.Pins
	}
	for _, st := range []string{"enrolling", "pinned", "withdrawing", "withdrawn", "failed"} {
		detail["pins_"+st] = strconv.FormatInt(counts[st], 10)
	}
	bytes := map[string]int64{}
	for _, r := range budget {
		bytes[r.Consumer] = r.Bytes
	}
	for _, c := range []string{"enrolment", "swarm", "gateway"} {
		detail[c+"_bytes_today"] = strconv.FormatInt(bytes[c], 10)
	}
	dailyCap := s.settingInt(instancesettings.KeyIPFSReferenceDailyBudgetBytes, instancesettings.DefaultIPFSReferenceDailyBudgetBytes)
	detail["daily_cap_bytes"] = strconv.FormatInt(dailyCap, 10)
	detail["holdback_days"] = strconv.FormatInt(
		s.settingInt(instancesettings.KeyIPFSReferenceHoldbackDays, instancesettings.DefaultIPFSReferenceHoldbackDays), 10)

	// First match wins: an enroller that is not running explains the rest.
	reason := s.referenceEnrollerReason(ctx)
	switch {
	case reason != "":
	case counts["failed"] > 0:
		reason = "failed_pins"
	// Owner ruling 2026-12-05, "Cap swarm reads only (Recommended)": viewer
	// (gateway) bytes replace HLS bytes one for one and have no daily cap, so
	// only enrolment + swarm are measured against it.
	case dailyCap > 0 && bytes["enrolment"]+bytes["swarm"] >= dailyCap:
		reason = "daily_cap_reached"
	}
	if reason == "" {
		return componentStatus{Status: "ok", Detail: detail}, true
	}
	detail["reason"] = reason
	return componentStatus{Status: "degraded", Error: referenceDegradedReasons[reason], Detail: detail}, true
}

// referenceEnrollerReason judges heartbeats under
// processheartbeat.RoleIPFSReferenceEnroller; "" means one is running. The
// enroller is a singleton, so a cleanly stopped one still means nothing enrols.
func (s *Server) referenceEnrollerReason(ctx context.Context) string {
	if s.processFleet == nil {
		return "enroller_unverified"
	}
	fctx, cancel := context.WithTimeout(ctx, systemProbeTimeout)
	defer cancel()
	processes, err := s.processFleet.List(fctx, time.Now())
	if err != nil {
		return "enroller_unverified"
	}
	reason := "enroller_missing"
	for _, p := range processes {
		if p.Role != processheartbeat.RoleIPFSReferenceEnroller {
			continue
		}
		if p.State == "running" {
			return ""
		}
		if p.State == "stale" {
			reason = "enroller_stale"
		}
	}
	return reason
}
