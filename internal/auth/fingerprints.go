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
// is shared by households, offices, mobile carriers and VPNs.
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
	ListFingerprintBackfill(ctx context.Context) ([]sqlcgen.ListFingerprintBackfillRow, error)
	PruneAccountFingerprints(ctx context.Context, arg sqlcgen.PruneAccountFingerprintsParams) (int64, error)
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
	arg := sqlcgen.RecordAccountFingerprintsParams{UserID: userID, FirstSeenAt: s.now(), LastSeenAt: s.now()}
	add := func(kind, source string) {
		arg.Kinds = append(arg.Kinds, kind)
		arg.Digests = append(arg.Digests, s.fingerprint(kind, source))
	}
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

func (s *Service) fingerprint(kind, source string) string {
	return s.fingerprintKey.Lasting(kind + ":" + source)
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

// SweepFingerprints fills in closed accounts from what sign-ins already
// remembered about them, then applies the retention. Returns rows removed.
func (s *Service) SweepFingerprints(ctx context.Context) (int64, error) {
	if s.fingerprintStore == nil {
		return 0, nil
	}
	rows, err := s.fingerprintStore.ListFingerprintBackfill(ctx)
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		if err := s.fingerprintStore.RecordAccountFingerprints(ctx, sqlcgen.RecordAccountFingerprintsParams{
			UserID: r.UserID, Kinds: []string{r.Kind}, Digests: []string{s.fingerprint(r.Kind, r.Source)},
			FirstSeenAt: r.FirstSeenAt, LastSeenAt: r.LastSeenAt,
		}); err != nil {
			return 0, err
		}
	}
	return s.fingerprintStore.PruneAccountFingerprints(ctx, sqlcgen.PruneAccountFingerprintsParams{
		Cutoff: s.now().Add(-fingerprintRetention), Keep: fingerprintKeep,
	})
}
