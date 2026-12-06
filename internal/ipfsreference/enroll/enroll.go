// Package enroll is the level-triggered reference enroller (build plan C7c,
// spec §0.3): each pass diffs the enrolment candidates (the eligibility view
// behind the hold-back gate) against the ledger and moves each one to a ledger
// state. It is the only writer of the ledger (boundary_test.go) and the only
// holder of an add-capable node client (kubo/boundary_test.go).
//
// Pass is pure over its three seams (ledger, storage, node); the subcommand
// that wires them, the single-enroller lock and the loop live elsewhere.
package enroll

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/ipfsreference/kubo"
	"github.com/vidra/vidra-core/internal/ipfsreference/tree"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Refusal codes, written to ipfs_reference_pins.last_error_code: a closed set
// an admin page can show. Each failed row carries exactly one.
const (
	CodeGenerationChanged  = "generation_changed"  // a new transcode, or the video left the view
	CodeNoLongerEligible   = "no_longer_eligible"  // a report opened or the clock restarted during the add
	CodeSharedMaster       = "shared_master"       // another video's live pin uses this master key
	CodeStorageUnavailable = "storage_unavailable" // listing or reading the tree failed
	CodeObjectChanged      = "object_changed"      // a playlist's bytes no longer match its listing
	CodeInvalidTree        = "invalid_tree"        // unsafe path, collision, or a malformed generation
	CodeIncomplete         = "incomplete"          // tree.ErrIncomplete
	CodeTooManyObjects     = "too_many_objects"    // tree.ErrTooManyObjects
	CodeTooLarge           = "too_large"           // tree.ErrTooLarge, or a playlist over maxPlaylistBytes
	CodeOverDailyBudget    = "over_daily_budget"   // the tree alone exceeds the whole daily budget
	CodeDanglingReference  = "dangling_reference"  // tree.ErrDanglingReference
	CodeUnreferenced       = "unreferenced"        // tree.ErrUnreferenced
	CodeBadPlaylist        = "bad_playlist"        // tree.ErrBadPlaylist
	CodeAddFailed          = "add_failed"          // the node refused or did not finish an add
	CodePinFailed          = "pin_failed"          // root recorded, pin failed: the row is withdrawn
	CodeInterrupted        = "interrupted"         // a previous pass stopped mid-enrolment
)

// permanentCodes are refusals that cannot heal until the video or the ledger
// changes (a new generation is a new candidate with no row, so it is never
// held back by these). They wait RetryPermanentAfter, not RetryFailedAfter.
var permanentCodes = []string{CodeSharedMaster, CodeInvalidTree, CodeTooManyObjects, CodeTooLarge,
	CodeOverDailyBudget, CodeDanglingReference, CodeUnreferenced, CodeBadPlaylist}

// selfWithdrawnCodes are the reasons a withdrawn row carries when the enroller,
// not the video, caused the withdrawal: a failed pin, an interrupted pass, a
// heal (withdraw.go), or a removal that failed on the way (its code replaces
// the first reason, so it may hide one; a video that came back then waits one
// delay more). The candidates query treats such a row as a failed one: it
// waits RetryFailedAfter and sorts after untried videos.
var selfWithdrawnCodes = []string{CodePinFailed, CodeInterrupted, CodeSharedBlock, CodeSharedBlockNoRow,
	CodeUnpinFailed, CodeWalkFailed, CodeBlockRmFailed}

// Floors on the retry delays: a row that never succeeds is re-read once per
// delay, so an unbounded delay of zero would re-read it on every pass.
const (
	MinRetryFailedAfter    = time.Hour
	MinRetryPermanentAfter = 24 * time.Hour
)

// maxPlaylistBytes bounds one playlist held in memory between the reference
// check and the add.
const maxPlaylistBytes = 8 << 20

// Ledger is the slice of the generated queries a pass uses; *sqlcgen.Queries
// satisfies it.
type Ledger interface {
	ListReferenceEnrolmentCandidates(ctx context.Context, arg sqlcgen.ListReferenceEnrolmentCandidatesParams) ([]sqlcgen.ListReferenceEnrolmentCandidatesRow, error)
	ListReferencePinsByState(ctx context.Context, arg sqlcgen.ListReferencePinsByStateParams) ([]sqlcgen.IpfsReferencePin, error)
	InsertReferencePin(ctx context.Context, arg sqlcgen.InsertReferencePinParams) (sqlcgen.InsertReferencePinRow, error)
	InsertReferenceObject(ctx context.Context, arg sqlcgen.InsertReferenceObjectParams) (int64, error)
	RecordReferencePinRoot(ctx context.Context, arg sqlcgen.RecordReferencePinRootParams) (int64, error)
	MarkReferencePinPinned(ctx context.Context, arg sqlcgen.MarkReferencePinPinnedParams) (int64, error)
	SetReferencePinState(ctx context.Context, arg sqlcgen.SetReferencePinStateParams) (int64, error)
	ReferenceBudgetToday(ctx context.Context) ([]sqlcgen.ReferenceBudgetTodayRow, error)
	AddReferenceBudgetBytes(ctx context.Context, arg sqlcgen.AddReferenceBudgetBytesParams) (int64, error)
	GetStreamingPlaylist(ctx context.Context, videoID uuid.UUID) (sqlcgen.StreamingPlaylist, error)
	PublicReferenceMasterKey(ctx context.Context, videoID uuid.UUID) (string, error)
	ReferenceEnrolmentGate(ctx context.Context, arg sqlcgen.ReferenceEnrolmentGateParams) (bool, error)
	ReferenceMasterKeyLiveElsewhere(ctx context.Context, arg sqlcgen.ReferenceMasterKeyLiveElsewhereParams) (bool, error)
	ReferenceEnrollEpochHeld(ctx context.Context, epoch int64) (bool, error)
}

// ErrFenced ends a pass whose ledger write was refused because a newer lock
// holder has taken the epoch since (LockKey): the write changed nothing.
var ErrFenced = errors.New("enroll: fenced out: a newer enroller holds the ledger epoch")

// Storage lists a prefix recursively (storage.Local and storage.S3) and opens
// an object.
type Storage interface {
	ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

// Node is the add-capable reference node client (*kubo.Client).
type Node interface {
	AddCopy(ctx context.Context, parts []kubo.Part) (string, error)
	Add(ctx context.Context, parts []kubo.Part) (string, error)
	PinAdd(ctx context.Context, root string) error
}

// Settings are read by the caller for each pass (admin settings, C3).
type Settings struct {
	HoldbackDays     int64
	DailyBudgetBytes int64         // shared by enrolment and swarm reads
	RetryFailedAfter time.Duration // a failed row is offered again after this
	// RetryPermanentAfter is the delay for permanentCodes; at least
	// MinRetryPermanentAfter and RetryFailedAfter.
	RetryPermanentAfter time.Duration
	Batch               int32 // candidates per pass
	// Epoch is the fencing token of this lock tenure (Loop.Fence); every ledger
	// write of the pass carries it.
	Epoch int64
}

// Report is what one pass did. Degraded means the daily budget stopped it.
type Report struct {
	Pinned, Failed int
	Degraded       bool
}

type Enroller struct {
	l     Ledger
	s     Storage
	n     Node
	epoch int64 // set per pass from Settings.Epoch
}

func New(l Ledger, s Storage, n Node) *Enroller { return &Enroller{l: l, s: s, n: n} }

type outcome int

const (
	skipped outcome = iota
	pinned
	failed
	overBudget
)

// Pass runs one reconcile. The caller must hold the single-enroller lock: a
// rootless enrolling row is then a leftover of an interrupted pass. Every
// candidate the pass reaches ends in a ledger row (pinned, failed, or
// withdrawing once a root is recorded: a failed pin or a failed last look), so
// no unprocessable candidate is offered first forever, and a failed row comes
// back only after its retry delay. The one exception halts the whole pass instead: a tree the
// remaining budget cannot cover is not started, nothing behind it runs ahead,
// and it is first again once the budget allows. An error is an infrastructure
// failure; the pass stops and the next one starts over.
func (e *Enroller) Pass(ctx context.Context, set Settings) (Report, error) {
	var rep Report
	e = &Enroller{l: e.l, s: e.s, n: e.n, epoch: set.Epoch}
	if set.RetryFailedAfter < MinRetryFailedAfter || set.RetryPermanentAfter < MinRetryPermanentAfter ||
		set.RetryPermanentAfter < set.RetryFailedAfter {
		return rep, fmt.Errorf("enroll: retry delays %s/%s below the floor %s/%s",
			set.RetryFailedAfter, set.RetryPermanentAfter, MinRetryFailedAfter, MinRetryPermanentAfter)
	}
	if err := e.failInterrupted(ctx); err != nil {
		return rep, err
	}
	used, err := e.used(ctx)
	if err != nil || used >= set.DailyBudgetBytes {
		rep.Degraded = err == nil
		return rep, err
	}
	cands, err := e.l.ListReferenceEnrolmentCandidates(ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{
		HoldbackDays: set.HoldbackDays, RetryFailedAfterSeconds: int64(set.RetryFailedAfter / time.Second),
		PermanentCodes: permanentCodes, RetryPermanentAfterSeconds: int64(set.RetryPermanentAfter / time.Second),
		SelfWithdrawnCodes: selfWithdrawnCodes, Lim: set.Batch})
	if err != nil {
		return rep, fmt.Errorf("enroll: candidates: %w", err)
	}
	for _, c := range cands {
		out, err := e.enrol(ctx, c, set)
		if err != nil {
			return rep, err
		}
		switch out {
		case pinned:
			rep.Pinned++
		case failed:
			rep.Failed++
		case overBudget:
			rep.Degraded = true
			return rep, nil
		}
	}
	return rep, nil
}

func (e *Enroller) failInterrupted(ctx context.Context) error {
	rows, err := e.l.ListReferencePinsByState(ctx, sqlcgen.ListReferencePinsByStateParams{State: "enrolling", Lim: 1000})
	if err != nil {
		return fmt.Errorf("enroll: list enrolling: %w", err)
	}
	// Only one enroller runs (the caller holds the lock), so a row still
	// enrolling when a pass starts was left by an interrupted one: a crash, or a
	// cancelled context in PinAdd or the last-look withdrawal. A rootless row
	// stored nothing a row can name, so it fails and the retry re-arms it. A row
	// with a root may have blocks on the node, or even a pin (a crash between
	// PinAdd and MarkReferencePinPinned), and left enrolling the origin would
	// keep approving its objects; it is withdrawn for the sweep instead.
	for _, r := range rows {
		to := "failed"
		if r.RootCid != nil {
			to = "withdrawing"
		}
		if err := e.move(ctx, r.ID, "enrolling", to, CodeInterrupted); err != nil {
			return err
		}
	}
	return nil
}

// used is today's enrolment + swarm bytes; viewer (gateway) reads are not
// budgeted (owner ruling 6).
func (e *Enroller) used(ctx context.Context) (int64, error) {
	rows, err := e.l.ReferenceBudgetToday(ctx)
	if err != nil {
		return 0, fmt.Errorf("enroll: budget: %w", err)
	}
	var used int64
	for _, r := range rows {
		if r.Consumer == "enrolment" || r.Consumer == "swarm" {
			used += r.Bytes
		}
	}
	return used, nil
}

// generation reads the video's served generation and whether it is still in
// the eligibility view.
func (e *Enroller) generation(ctx context.Context, video uuid.UUID) (tree.Generation, bool, error) {
	sp, err := e.l.GetStreamingPlaylist(ctx, video)
	if errors.Is(err, pgx.ErrNoRows) {
		return tree.Generation{}, false, nil
	}
	if err != nil {
		return tree.Generation{}, false, fmt.Errorf("enroll: streaming playlist: %w", err)
	}
	gen := tree.Generation{VideoID: video.String(), MasterKey: sp.MasterKey, Format: sp.Format}
	viewKey, err := e.l.PublicReferenceMasterKey(ctx, video)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen, false, nil
	}
	if err != nil {
		return gen, false, fmt.Errorf("enroll: eligibility: %w", err)
	}
	return gen, sp.State == "ready" && viewKey == sp.MasterKey, nil
}

// lastLook re-asks everything that made the tree a candidate, after the add
// and before pinning: the same generation in the view, and the whole
// candidates gate (clock, hold-back, open report; ruling 2). It returns the
// refusal code, or "" when the tree may still be pinned.
func (e *Enroller) lastLook(ctx context.Context, video uuid.UUID, gen tree.Generation, holdbackDays int64) (string, error) {
	now, ok, err := e.generation(ctx, video)
	if err != nil {
		return "", err
	}
	if !ok || now != gen {
		return CodeGenerationChanged, nil
	}
	gated, err := e.l.ReferenceEnrolmentGate(ctx, sqlcgen.ReferenceEnrolmentGateParams{
		VideoID: video, MasterKey: gen.MasterKey, HoldbackDays: holdbackDays})
	if err != nil {
		return "", fmt.Errorf("enroll: enrolment gate: %w", err)
	}
	if !gated {
		return CodeNoLongerEligible, nil
	}
	return "", nil
}

// cost is what enrolling t reads from storage: every object once, and the
// small objects that are not playlists twice (copy add, then nocopy add;
// playlists are held in memory between the two).
func cost(t tree.Tree) int64 {
	n := t.Bytes
	for _, o := range t.Objects {
		if o.Tiny && path.Ext(o.RelPath) != ".m3u8" {
			n += o.Size
		}
	}
	return n
}

func (e *Enroller) enrol(ctx context.Context, c sqlcgen.ListReferenceEnrolmentCandidatesRow, set Settings) (outcome, error) {
	used, err := e.used(ctx)
	if err != nil || used >= set.DailyBudgetBytes {
		return overBudget, err
	}
	gen, ok, err := e.generation(ctx, c.VideoID)
	if err != nil {
		return 0, err
	}
	code := ""
	if !ok || gen.MasterKey != c.MasterKey {
		code = CodeGenerationChanged
	}
	var t tree.Tree
	if code == "" {
		shared, err := e.l.ReferenceMasterKeyLiveElsewhere(ctx, sqlcgen.ReferenceMasterKeyLiveElsewhereParams{
			MasterKey: c.MasterKey, VideoID: c.VideoID})
		if err != nil {
			return 0, fmt.Errorf("enroll: shared master: %w", err)
		}
		if shared {
			code = CodeSharedMaster
		} else if t, code, err = e.build(ctx, gen); err != nil {
			return 0, err
		}
	}
	if code == "" && cost(t) > set.DailyBudgetBytes {
		code = CodeOverDailyBudget
	} else if code == "" && used+cost(t) > set.DailyBudgetBytes {
		return overBudget, nil
	}
	row, err := e.l.InsertReferencePin(ctx, sqlcgen.InsertReferencePinParams{
		VideoID: c.VideoID, MasterKey: c.MasterKey, Chunker: ipfsreference.Chunker,
		ChunkSize: ipfsreference.ChunkSize, CidVersion: ipfsreference.CIDVersion,
		RawLeaves: ipfsreference.RawLeaves, WrapWithDirectory: ipfsreference.WrapWithDirectory, Epoch: e.epoch})
	if errors.Is(err, pgx.ErrNoRows) {
		// A live row appeared since the candidates were read, or the fence.
		return skipped, e.fenced(ctx)
	}
	if err != nil {
		return 0, fmt.Errorf("enroll: insert pin: %w", err)
	}
	if code != "" {
		return failed, e.fail(ctx, row.ID, code)
	}
	var read atomic.Int64
	out, err := e.add(ctx, row.ID, c.VideoID, t, set.HoldbackDays, &read)
	if n := read.Load(); n > 0 {
		// Not fenced: the bytes were read, so even a fenced-out pass charges them
		// (refusing it would undercount the daily cap on every failover).
		if _, berr := e.l.AddReferenceBudgetBytes(context.WithoutCancel(ctx), sqlcgen.AddReferenceBudgetBytesParams{
			Consumer: "enrolment", Bytes: n}); berr != nil && err == nil {
			err = fmt.Errorf("enroll: budget: %w", berr)
		}
	}
	return out, err
}

// build lists only the generation's directory, recursively, and builds its
// tree. A refusal is a code; only a cancelled pass is an error.
func (e *Enroller) build(ctx context.Context, gen tree.Generation) (tree.Tree, string, error) {
	prefix, err := tree.Prefix(gen)
	if err != nil {
		return tree.Tree{}, CodeInvalidTree, nil
	}
	listing, err := e.s.ListObjects(ctx, prefix)
	if err != nil {
		return tree.Tree{}, CodeStorageUnavailable, ctx.Err()
	}
	stored := make([]tree.Stored, len(listing))
	for i, o := range listing {
		stored[i] = tree.Stored{Key: o.Key, Size: o.Size}
	}
	t, err := tree.Build(gen, stored)
	if err != nil {
		return t, refusal(err), nil
	}
	return t, "", nil
}

func refusal(err error) string {
	for _, m := range []struct {
		err  error
		code string
	}{
		{tree.ErrTooManyObjects, CodeTooManyObjects}, {tree.ErrTooLarge, CodeTooLarge},
		{tree.ErrIncomplete, CodeIncomplete}, {tree.ErrDanglingReference, CodeDanglingReference},
		{tree.ErrUnreferenced, CodeUnreferenced}, {tree.ErrBadPlaylist, CodeBadPlaylist},
	} {
		if errors.Is(err, m.err) {
			return m.code
		}
	}
	return CodeInvalidTree
}

// add records the objects, checks the playlists it then adds, adds and pins.
func (e *Enroller) add(ctx context.Context, id int64, video uuid.UUID, t tree.Tree, holdbackDays int64, read *atomic.Int64) (outcome, error) {
	for _, o := range t.Objects {
		// No hash: core records none for HLS objects, so sha256 is NULL (0202),
		// never an empty string.
		if n, err := e.l.InsertReferenceObject(ctx, sqlcgen.InsertReferenceObjectParams{
			Oid: o.OID, PinID: id, RelPath: o.RelPath, ObjectKey: o.ObjectKey, Size: o.Size, Epoch: e.epoch}); err != nil || n != 1 {
			return 0, e.zeroRows(ctx, err, "enroll: record object %s: rows %d: %v", o.RelPath, n, err)
		}
	}
	bodies, code := e.playlists(ctx, t, read)
	if code == "" {
		if err := tree.CheckReferences(t, bodies); err != nil {
			code = refusal(err)
		}
	}
	if code != "" {
		return failed, e.fail(ctx, id, code)
	}
	var all, tiny []kubo.Part
	for _, o := range t.Objects {
		p := kubo.Part{Name: o.RelPath, Abspath: o.OriginURL, Open: e.opener(o.ObjectKey, read)}
		if body, ok := bodies[o.RelPath]; ok {
			// The node gets the very bytes CheckReferences approved.
			p.Open = func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		}
		all = append(all, p)
		if o.Tiny {
			tiny = append(tiny, p)
		}
	}
	// Tiny files first, by copy, so the nocopy add below finds their blocks
	// already stored. A failed add fails the row; it never falls back to copying
	// the whole tree (spec §6.5).
	if len(tiny) > 0 {
		if _, err := e.n.AddCopy(ctx, tiny); err != nil {
			return failed, e.fail(ctx, id, CodeAddFailed)
		}
	}
	root, err := e.n.Add(ctx, all)
	if err != nil {
		return failed, e.fail(ctx, id, CodeAddFailed)
	}
	// The add stored blocks (the copied small files at least), so the root is
	// recorded whatever the last look says: a row naming it is how the
	// withdrawal sweep finds and removes them.
	if n, err := e.l.RecordReferencePinRoot(ctx, sqlcgen.RecordReferencePinRootParams{ID: id, RootCid: root, Epoch: e.epoch}); err != nil || n != 1 {
		err = e.zeroRows(ctx, err, "enroll: record root: rows %d: %v", n, err)
		if errors.Is(err, ErrFenced) {
			// The add stored blocks no row names: say which, for an operator.
			err = fmt.Errorf("%w (root %s was added to the node and is not recorded)", err, root)
		}
		return 0, err
	}
	// Last look before pinning: a tree that lost eligibility during the add
	// (new generation, left the view, report opened, clock restarted) is
	// withdrawn, never pinned.
	if code, err := e.lastLook(ctx, video, t.Generation, holdbackDays); err != nil {
		return 0, err
	} else if code != "" {
		return failed, e.move(ctx, id, "enrolling", "withdrawing", code)
	}
	if err := e.n.PinAdd(ctx, root); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return failed, e.move(ctx, id, "enrolling", "withdrawing", CodePinFailed)
	}
	if n, err := e.l.MarkReferencePinPinned(ctx, sqlcgen.MarkReferencePinPinnedParams{
		ID: id, RootCid: root, Bytes: t.Bytes, Objects: int32(len(t.Objects)), Epoch: e.epoch}); err != nil || n != 1 {
		return 0, e.zeroRows(ctx, err, "enroll: mark pinned: rows %d: %v", n, err)
	}
	return pinned, nil
}

// playlists reads every playlist of t once, exactly its listed size.
func (e *Enroller) playlists(ctx context.Context, t tree.Tree, read *atomic.Int64) (map[string][]byte, string) {
	bodies := map[string][]byte{}
	for _, o := range t.Objects {
		if path.Ext(o.RelPath) != ".m3u8" {
			continue
		}
		if o.Size > maxPlaylistBytes {
			return nil, CodeTooLarge
		}
		rc, err := e.opener(o.ObjectKey, read)(ctx)
		if err != nil {
			return nil, CodeStorageUnavailable
		}
		b, err := io.ReadAll(io.LimitReader(rc, o.Size+1))
		_ = rc.Close()
		if err != nil {
			return nil, CodeStorageUnavailable
		}
		if int64(len(b)) != o.Size {
			return nil, CodeObjectChanged
		}
		bodies[o.RelPath] = b
	}
	return bodies, ""
}

// opener opens key from storage and counts every byte read into read, which is
// what the pass adds to the enrolment budget.
func (e *Enroller) opener(key string, read *atomic.Int64) func(context.Context) (io.ReadCloser, error) {
	return func(ctx context.Context) (io.ReadCloser, error) {
		rc, err := e.s.Open(ctx, key)
		if err != nil {
			return nil, err
		}
		return counted{rc, read}, nil
	}
}

type counted struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c counted) Read(p []byte) (int, error) {
	k, err := c.ReadCloser.Read(p)
	c.n.Add(int64(k))
	return k, err
}

func (e *Enroller) fail(ctx context.Context, id int64, code string) error {
	return e.move(ctx, id, "enrolling", "failed", code)
}

// move records a refusal. A cancelled pass records nothing: the row stays
// enrolling and the next pass fails it as interrupted.
func (e *Enroller) move(ctx context.Context, id int64, from, to, code string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := e.l.SetReferencePinState(ctx, sqlcgen.SetReferencePinStateParams{ID: id, FromState: from, ToState: to,
		ErrorCode: code, Epoch: e.epoch})
	if err != nil || n != 1 {
		return e.zeroRows(ctx, err, "enroll: %s -> %s (%s): rows %d: %v", from, to, code, n, err)
	}
	return nil
}

// zeroRows is the error for a write that failed or matched no row: ErrFenced
// when it matched none because the epoch has moved on, else the formatted one.
func (e *Enroller) zeroRows(ctx context.Context, err error, format string, args ...any) error {
	if err == nil {
		if ferr := e.fenced(ctx); ferr != nil {
			return ferr
		}
	}
	return fmt.Errorf(format, args...)
}

// fenced asks, after a write matched no row, whether the fence refused it. Within
// one schema lifetime the epoch only grows, so one that has moved on now had
// moved on at the write, and one that has not was this pass's then too. (A 0206
// down/up resets it to 0; every carried epoch is then refused until the loop
// bumps again, which it does after any ErrFenced.)
func (e *Enroller) fenced(ctx context.Context) error { return fenced(ctx, e.l, e.epoch) }

func fenced(ctx context.Context, l interface {
	ReferenceEnrollEpochHeld(context.Context, int64) (bool, error)
}, epoch int64) error {
	held, err := l.ReferenceEnrollEpochHeld(ctx, epoch)
	if err != nil {
		return fmt.Errorf("enroll: epoch: %w", err)
	}
	if !held {
		return ErrFenced
	}
	return nil
}
