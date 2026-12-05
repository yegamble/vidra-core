package instancesettings

import (
	"context"
	"strconv"
	"testing"
)

// TestIPFSReferenceSettings pins the four owner-ruled knobs of the verified
// IPFS playback design (rulings 2, 4, 6, 7 and 12 of 2026-12-05): their kinds,
// defaults, bounds and admin placement. Nothing reads them yet; later slices
// (enroller, origin, instance endpoint, admin page) consume exactly these
// values, so a drifted default here would silently change what was ruled.
func TestIPFSReferenceSettings(t *testing.T) {
	svc := NewService(newFakeRepo(), testDefaults())
	_ = svc.Load(context.Background())

	ints := []struct {
		key      string
		def      int64
		min, max int64 // max 0 = only the registry-wide maxSafeInt ceiling
	}{
		// Ruling 2: K days of hold-back with no open report, default 7.
		{KeyIPFSReferenceHoldbackDays, 7, 0, 365},
		// Rulings 4 and 6: 25 GiB/day, shared by swarm and enrolment reads.
		{KeyIPFSReferenceDailyBudgetBytes, 26843545600, 1 << 30, 0},
		// Ruling 12: 100 Mbit/s total viewer gateway ceiling, no daily cap.
		{KeyIPFSReferenceGatewayBytesPerSecond, 12500000, 125000, 0},
	}
	for _, c := range ints {
		if kind, ok := KindOf(c.key); !ok || kind != KindInt {
			t.Errorf("%s: kind = %q registered=%v, want int", c.key, kind, ok)
			continue
		}
		if got := svc.Int(c.key); got != c.def {
			t.Errorf("%s default = %d, want %d", c.key, got, c.def)
		}
		if err := Validate(c.key, strconv.FormatInt(c.min, 10)); err != nil {
			t.Errorf("%s: minimum %d rejected: %v", c.key, c.min, err)
		}
		if err := Validate(c.key, strconv.FormatInt(c.min-1, 10)); err == nil {
			t.Errorf("%s: %d below the minimum accepted", c.key, c.min-1)
		}
		max := c.max
		if max == 0 {
			max = maxSafeInt
		}
		if err := Validate(c.key, strconv.FormatInt(max, 10)); err != nil {
			t.Errorf("%s: maximum %d rejected: %v", c.key, max, err)
		}
		if err := Validate(c.key, strconv.FormatInt(max+1, 10)); err == nil {
			t.Errorf("%s: %d above the maximum accepted", c.key, max+1)
		}
	}

	// Ruling 7: opt-in first; an admin may later make verified playback the
	// default. Off by default.
	if kind, ok := KindOf(KeyPlayerIPFSVerifiedDefault); !ok || kind != KindBool {
		t.Errorf("%s: kind = %q registered=%v, want bool", KeyPlayerIPFSVerifiedDefault, kind, ok)
	}
	if svc.Bool(KeyPlayerIPFSVerifiedDefault) {
		t.Errorf("%s default = true, want false", KeyPlayerIPFSVerifiedDefault)
	}

	// All four sit together so the admin finds them in one place.
	for _, key := range []string{
		KeyIPFSReferenceHoldbackDays, KeyIPFSReferenceDailyBudgetBytes,
		KeyIPFSReferenceGatewayBytesPerSecond, KeyPlayerIPFSVerifiedDefault,
	} {
		e := snapshotByKey(t, svc, key)
		if e.Page != PageAdvanced || e.Section != "ipfs_reference" {
			t.Errorf("%s placed at %s/%s, want %s/ipfs_reference", key, e.Page, e.Section, PageAdvanced)
		}
	}
}
