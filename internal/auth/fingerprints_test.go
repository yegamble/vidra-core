package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type fakeFingerprints struct {
	rows     map[uuid.UUID]map[string]string // user -> kind -> newest digest
	calls    int
	err      error
	backfill []sqlcgen.ListFingerprintBackfillRow
	cutoff   time.Time
	capped   int64
	cleared  int
}

func (f *fakeFingerprints) RecordAccountFingerprints(_ context.Context, a sqlcgen.RecordAccountFingerprintsParams) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	if f.rows[a.UserID] == nil {
		f.rows[a.UserID] = map[string]string{}
	}
	for i, k := range a.Kinds {
		f.rows[a.UserID][k] = a.Digests[i]
	}
	return nil
}
func (f *fakeFingerprints) ListFingerprintBackfill(context.Context, float64) ([]sqlcgen.ListFingerprintBackfillRow, error) {
	return f.backfill, nil
}
func (f *fakeFingerprints) PruneAccountFingerprints(_ context.Context, cutoff time.Time) (int64, error) {
	f.cutoff = cutoff
	return 0, nil
}
func (f *fakeFingerprints) DeleteTracesOfDeletedAccounts(context.Context) error {
	f.cleared++
	return nil
}
func (f *fakeFingerprints) CapAccountFingerprints(_ context.Context, keep int64) (int64, error) {
	f.capped = keep
	return 0, nil
}

func fingerprintEnv(secret string) (*Service, *fakeFingerprints) {
	f := &fakeFingerprints{rows: map[uuid.UUID]map[string]string{}}
	return NewService(newFakeRepo(), newTestIssuer(), time.Hour, WithFingerprints(f, []byte(secret))), f
}

func signUp(t *testing.T, svc *Service, name, addr, token, ua string) (uuid.UUID, Tokens) {
	t.Helper()
	u, tok, err := svc.Register(WithClient(context.Background(), addr, token),
		RegisterInput{Username: name, Email: name + "@example.test", Password: "supersecret"}, ua)
	if err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
	return u.ID, tok
}

func TestFingerprintsLinkAccountsWithoutStoringTheSource(t *testing.T) {
	svc, f := fingerprintEnv("secret")
	a, _ := signUp(t, svc, "a", "203.0.113.7", "tok", uaChromeMac)
	b, _ := signUp(t, svc, "b", "203.0.113.7", "tok", uaChromeMac)
	near, _ := signUp(t, svc, "near", "203.0.113.99", "other", uaChromeMac)
	for _, k := range []string{fingerprintDevice, fingerprintAddress, fingerprintNetwork} {
		if f.rows[a][k] == "" || f.rows[a][k] != f.rows[b][k] {
			t.Errorf("%s: same source gave %q and %q", k, f.rows[a][k], f.rows[b][k])
		}
		if strings.Contains(f.rows[a][k], "203.0.113") {
			t.Errorf("%s holds the address", k)
		}
	}
	if f.rows[near][fingerprintNetwork] != f.rows[a][fingerprintNetwork] {
		t.Error("two addresses in one /24 must share the network")
	}
	if f.rows[near][fingerprintAddress] == f.rows[a][fingerprintAddress] || f.rows[near][fingerprintDevice] == f.rows[a][fingerprintDevice] {
		t.Error("a different address or device matched")
	}
	other, g := fingerprintEnv("another secret")
	c, _ := signUp(t, other, "c", "203.0.113.7", "tok", uaChromeMac)
	if g.rows[c][fingerprintAddress] == f.rows[a][fingerprintAddress] {
		t.Error("the digest does not depend on the secret")
	}
}

func TestFingerprintsRecordedOnRefresh(t *testing.T) {
	svc, f := fingerprintEnv("secret")
	u, tok := signUp(t, svc, "a", "203.0.113.7", "", uaChromeMac)
	before := f.rows[u][fingerprintAddress]
	if _, _, err := svc.Refresh(WithClient(context.Background(), "198.51.100.4", ""), tok.RefreshToken, uaChromeMac); err != nil {
		t.Fatal(err)
	}
	if f.rows[u][fingerprintAddress] == before {
		t.Error("a refresh from a new address was not recorded")
	}
}

func TestPublicAddress(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7":           "203.0.113.7/32",
		"::ffff:203.0.113.7":    "203.0.113.7/32",
		"2606:4700:1:2:3:4:5:6": "2606:4700:1:2::/64",
		"10.0.0.1":              "",
		"100.64.1.1":            "",
		"127.0.0.1":             "",
		"::1":                   "",
		"fe80::1%en0":           "",
		"fd00::1":               "",
		"":                      "",
		"nonsense":              "",
	} {
		if got, ok := publicAddress(in); got != want || ok != (want != "") {
			t.Errorf("publicAddress(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestFingerprintsNeverFailASignInAndNeedASecret(t *testing.T) {
	svc, f := fingerprintEnv("secret")
	f.err = errors.New("down")
	signUp(t, svc, "a", "203.0.113.7", "tok", uaChromeMac)
	if f.calls != 1 {
		t.Errorf("calls = %d, want 1", f.calls)
	}
	off, g := fingerprintEnv("")
	signUp(t, off, "b", "203.0.113.7", "tok", uaChromeMac)
	if g.calls != 0 {
		t.Error("recorded without a secret")
	}
}

// What is backfilled for a closed account must match what a live sign-in from the
// same device and network records.
func TestSweepBackfillMatchesLiveSignIns(t *testing.T) {
	svc, f := fingerprintEnv("secret")
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	live, _ := signUp(t, svc, "back", "203.0.113.7", "tok", uaChromeMac)
	closed := uuid.New()
	browser, os := uaLabel(uaChromeMac)
	f.backfill = []sqlcgen.ListFingerprintBackfillRow{
		{UserID: closed, Kind: fingerprintDevice, Source: deviceHash("tok", browser, os)},
		{UserID: closed, Kind: fingerprintNetwork, Source: strings.TrimPrefix(okScope(ipScope("203.0.113.7")), "ok:")},
		{UserID: uuid.New(), Kind: fingerprintNetwork, Source: "ip:172.18.0.0/24"},
		{UserID: uuid.New(), Kind: fingerprintNetwork, Source: "ip:unknown"},
	}
	calls := f.calls
	if _, err := svc.SweepFingerprints(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.calls != calls+1 {
		t.Errorf("writes = %d, want one for the closed account and none for a private or unknown network", f.calls-calls)
	}
	for _, k := range []string{fingerprintDevice, fingerprintNetwork} {
		if f.rows[closed][k] != f.rows[live][k] {
			t.Errorf("%s: backfilled value does not match a live one", k)
		}
	}
	if want := now.Add(-90 * 24 * time.Hour); !f.cutoff.Equal(want) {
		t.Errorf("cutoff = %v, want %v", f.cutoff, want)
	}
	if f.capped != fingerprintKeep || f.cleared != 1 {
		t.Errorf("cap = %d, deleted-account cleanups = %d; the sweep must run both", f.capped, f.cleared)
	}
}
