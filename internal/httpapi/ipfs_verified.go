package httpapi

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/ipfs"
	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Verified IPFS playback (spec 2026-09-20-ipfs-reference-pinning-design.md
// §0.4): a playback session tells the player that this exact generation is
// pinned on the site's own reference node, so an opted-in hls.js player can
// fetch it through the same-origin /ipfs/ gateway and hash-check every block.
//
// The ledger is the only source. PinnedReferenceForVideo returns a row only
// while it is `pinned` AND its (video, generation) is still in
// ipfs_public_reference_videos — the eligibility view that
// TestIPFSReferenceViewNeverWiderThanAnonymousGate holds to the anonymous media
// gate. A row lags a privacy, password, sensitivity, block or ban change until
// the withdrawal sweep runs; the join makes that lag invisible here, so the
// session is never what leaks a root for a video that just stopped being
// anonymously playable. No second eligibility rule is written in Go.

// referencePinReader is the one ledger read the session makes;
// *sqlcgen.Queries satisfies it.
type referencePinReader interface {
	PinnedReferenceForVideo(context.Context, sqlcgen.PinnedReferenceForVideoParams) (sqlcgen.IpfsReferencePin, error)
}

// WithReferencePins wires the ledger read behind ipfs_verified. It offers
// nothing unless IPFS_VERIFIED_PLAYBACK is also on.
func WithReferencePins(r referencePinReader) Option {
	return func(s *Server) { s.referencePins = r }
}

// playbackSessionIPFSVerified is the session's verified-IPFS block.
type playbackSessionIPFSVerified struct {
	RootCID     string `json:"root_cid"`
	Path        string `json:"path"`
	GatewayPath string `json:"gateway_path"`
}

// verifiedMasterFile is the master playlist's path inside the wrapped
// generation directory: the view admits only .../r<N>/master.m3u8 keys.
const verifiedMasterFile = "master.m3u8"

// referenceLedgerTimeout bounds the ledger read like the proxied reference
// check does: a slow database degrades to "no verified copy", never to a slow
// session.
const referenceLedgerTimeout = 400 * time.Millisecond

// sessionIPFSVerified returns the block for the generation the session serves,
// or nil. Every failure, including a ledger error, is nil: the player then
// plays exactly as it does without the feature.
func (s *Server) sessionIPFSVerified(ctx context.Context, id uuid.UUID, masterKey string) *playbackSessionIPFSVerified {
	if s.cfg == nil || !s.cfg.IPFSVerifiedPlayback || s.referencePins == nil || masterKey == "" {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, referenceLedgerTimeout)
	defer cancel()
	pin, err := s.referencePins.PinnedReferenceForVideo(readCtx, sqlcgen.PinnedReferenceForVideoParams{VideoID: id, MasterKey: masterKey})
	if err != nil {
		// A request whose own context is done (the client hung up) is not a
		// ledger fault. A slow or broken ledger fails every session at once, so
		// it is reported once per interval with a count, not once per session.
		if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil && s.logger != nil {
			if ok, suppressed := s.referenceLedgerWarn.allow(time.Now()); ok {
				s.logger.WarnContext(ctx, "ipfs_verified: ledger read failed; sessions served without it",
					"err", err, "suppressed", suppressed)
			}
		}
		return nil
	}
	// The query already filters on all of this; checking again costs nothing
	// and keeps a mis-wired reader from offering another generation's root.
	if pin.State != "pinned" || pin.VideoID != id || pin.MasterKey != masterKey ||
		pin.RootCid == nil || !frozenAddParams(pin) {
		return nil
	}
	root := *pin.RootCid
	// A wrapped playback tree's root is a sha2-256 dag-pb CIDv1 ("bafybei…").
	// Anything else would put an unchecked string into a URL path.
	if ipfs.ValidateCID(root) != nil || !strings.HasPrefix(root, "bafybei") {
		return nil
	}
	return &playbackSessionIPFSVerified{
		RootCID:     root,
		Path:        verifiedMasterFile,
		GatewayPath: ipfsreference.GatewayPathPrefix + root + "/" + verifiedMasterFile,
	}
}

// referenceLedgerWarnEvery is the most often a failing ledger is logged.
const referenceLedgerWarnEvery = time.Minute

// warnGate lets one warning through per interval and counts the rest.
type warnGate struct {
	next       atomic.Int64 // unix nanos before which warnings are suppressed
	suppressed atomic.Int64
}

// allow reports whether to log now and how many warnings were suppressed
// since the last one that was.
func (g *warnGate) allow(now time.Time) (bool, int64) {
	n := g.next.Load()
	if now.UnixNano() < n || !g.next.CompareAndSwap(n, now.Add(referenceLedgerWarnEvery).UnixNano()) {
		g.suppressed.Add(1)
		return false, 0
	}
	return true, g.suppressed.Swap(0)
}

// frozenAddParams reports whether a row was added under today's frozen
// parameters. A root added under any other parameters is still recorded (so it
// can be withdrawn) but is never offered: its blocks would not match a rebuild.
func frozenAddParams(p sqlcgen.IpfsReferencePin) bool {
	return p.Chunker == ipfsreference.Chunker && p.ChunkSize == ipfsreference.ChunkSize &&
		p.CidVersion == ipfsreference.CIDVersion && p.RawLeaves == ipfsreference.RawLeaves &&
		p.WrapWithDirectory == ipfsreference.WrapWithDirectory
}
