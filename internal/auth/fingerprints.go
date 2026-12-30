package auth

import (
	"context"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/pseudonym"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Account fingerprints: which accounts were used from the same device, address
// or network. They exist so staff can recognise someone coming back after a ban.
//
// Only keyed digests are stored, never an address, cookie or User-Agent. They are
// recorded where a session is created, so every sign-in, sign-up and refresh is
// covered by one call, and a failure never fails the sign-in.
//
// They are evidence for a person to weigh, not a verdict: an address or network
// is shared by households, offices, mobile carriers and VPNs. A missing match says
// nothing either: the cookie is the client's to clear or change.
const (
	fingerprintDevice  = "device"
	fingerprintAddress = "address"
	fingerprintNetwork = "network"

	fingerprintRetention = 90 * 24 * time.Hour
	// fingerprintKeep bounds what one account can accumulate per kind.
	fingerprintKeep = 200
	// fingerprintDomain binds the key to this purpose. Changing it, or rotating
	// the server secret, makes every stored digest unmatchable.
	fingerprintDomain = "vidra/account-fingerprint/v1"
)

// FingerprintStore is the persistence fingerprints need. *sqlcgen.Queries
// satisfies it; without one nothing is recorded.
type FingerprintStore interface {
	RecordAccountFingerprints(ctx context.Context, arg sqlcgen.RecordAccountFingerprintsParams) error
	ListFingerprintBackfill(ctx context.Context, retentionSeconds float64) ([]sqlcgen.ListFingerprintBackfillRow, error)
	PruneAccountFingerprints(ctx context.Context, cutoff time.Time) (int64, error)
	CapAccountFingerprints(ctx context.Context, keep int64) (int64, error)
	DeleteTracesOfDeletedAccounts(ctx context.Context) error
}

// WithFingerprints enables recording, keyed from the server secret. An empty
// secret leaves it off: an unkeyed hash of an address is trivially reversed.
func WithFingerprints(st FingerprintStore, secret []byte) Option {
	return func(s *Service) {
		if d := pseudonym.New(secret, fingerprintDomain); d != nil {
			s.fingerprintStore, s.fingerprintKey = st, d
		}
	}
}

type requestClientKey struct{}

type requestClient struct{ addr, deviceToken string }

// WithClient carries the request's address and existing device cookie (either may
// be empty) to where the session is created.
func WithClient(ctx context.Context, addr, deviceToken string) context.Context {
	return context.WithValue(ctx, requestClientKey{}, requestClient{addr: addr, deviceToken: deviceToken})
}

// recordFingerprints notes where a new session came from. Best effort.
func (s *Service) recordFingerprints(ctx context.Context, userID uuid.UUID, userAgent string) {
	if s.fingerprintStore == nil {
		return
	}
	c, _ := ctx.Value(requestClientKey{}).(requestClient)
	// A sign-in mints a token for a browser that had none.
	if tok, _ := ctx.Value(deviceTokenKey{}).(string); tok != "" {
		c.deviceToken = tok
	}
	arg := sqlcgen.RecordAccountFingerprintsParams{UserID: userID}
	now := s.now()
	add := func(kind, source string) { s.addFingerprint(&arg, kind, source, now, now) }
	if c.deviceToken != "" {
		browser, os := uaLabel(userAgent)
		add(fingerprintDevice, deviceHash(c.deviceToken, browser, os))
	}
	if addr, ok := publicAddress(c.addr); ok {
		add(fingerprintAddress, addr)
		add(fingerprintNetwork, ipScope(c.addr))
	}
	if len(arg.Kinds) > 0 {
		_ = s.fingerprintStore.RecordAccountFingerprints(ctx, arg)
	}
}

func (s *Service) addFingerprint(arg *sqlcgen.RecordAccountFingerprintsParams, kind, source string, first, last time.Time) {
	arg.Kinds = append(arg.Kinds, kind)
	arg.Digests = append(arg.Digests, s.fingerprintKey.Lasting(kind+":"+source))
	arg.FirstSeen = append(arg.FirstSeen, first)
	arg.LastSeen = append(arg.LastSeen, last)
}

// publicAddress normalises an address for comparison. IPv6 is reduced to its /64,
// the part a household keeps while the rest changes daily. A private or unknown
// address is refused: behind a misconfigured proxy every visitor would share it,
// which would link every account to every other.
func publicAddress(raw string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	addr = addr.Unmap().WithZone("")
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || carrierNAT.Contains(addr) {
		return "", false
	}
	bits := 64
	if addr.Is4() {
		bits = 32
	}
	p, _ := addr.Prefix(bits)
	return p.String(), true
}

// carrierNAT (RFC 6598) is private in practice, though IsPrivate says otherwise.
var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

// SweepFingerprints fills in accounts staff closed from what sign-ins already
// remembered about them, then applies the retention and the per-account cap.
// Returns rows removed. The retention comes first so a slow cap cannot delay it.
func (s *Service) SweepFingerprints(ctx context.Context) (int64, error) {
	if s.fingerprintStore == nil {
		return 0, nil
	}
	rows, err := s.fingerprintStore.ListFingerprintBackfill(ctx, fingerprintRetention.Seconds())
	if err != nil {
		return 0, err
	}
	// One write per account: a half-written account would not be offered again.
	for len(rows) > 0 {
		arg := sqlcgen.RecordAccountFingerprintsParams{UserID: rows[0].UserID}
		for len(rows) > 0 && rows[0].UserID == arg.UserID {
			r := rows[0]
			rows = rows[1:]
			if r.Kind == fingerprintNetwork && !publicNetwork(r.Source) {
				continue
			}
			s.addFingerprint(&arg, r.Kind, r.Source, r.FirstSeenAt, r.LastSeenAt)
		}
		if len(arg.Kinds) == 0 {
			continue
		}
		if err := s.fingerprintStore.RecordAccountFingerprints(ctx, arg); err != nil {
			return 0, err
		}
	}
	expired, err := s.fingerprintStore.PruneAccountFingerprints(ctx, s.now().Add(-fingerprintRetention))
	if err != nil {
		return 0, err
	}
	if err := s.fingerprintStore.DeleteTracesOfDeletedAccounts(ctx); err != nil {
		return expired, err
	}
	excess, err := s.fingerprintStore.CapAccountFingerprints(ctx, fingerprintKeep)
	return expired + excess, err
}

// publicNetwork reports whether an ipScope value names a public network.
func publicNetwork(scope string) bool {
	p, err := netip.ParsePrefix(strings.TrimPrefix(scope, "ip:"))
	if err != nil {
		return false
	}
	_, ok := publicAddress(p.Addr().String())
	return ok
}
