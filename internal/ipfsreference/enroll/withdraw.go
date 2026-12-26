package enroll

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/vidra/vidra-core/internal/ipfs"
	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/ipfsreference/kubo"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The withdrawal sweep (build plan C7d). Withdrawal removes the blocks, not
// only the pin (council ruling, round 2): a pinned (video, generation) that
// leaves the gate, and every withdrawing row (including an interrupted
// enrolment with a root, which Pass moves there), ends with no pin and none of
// its own blocks on the node.
//
// Sweeper.Pass must run under the same single-enroller lock as Enroller.Pass:
// the add uses pin=false, so a removal racing an add could delete a block the
// add has just stored and not yet pinned.

// Sweep reason codes, written to last_error_code.
const (
	CodeLeftGate         = "left_gate"           // the video left the eligibility view
	CodeSharedBlock      = "shared_block"        // withdrawn to heal a block shared with a withdrawn video
	CodeSharedBlockNoRow = "shared_block_no_row" // a block read through this video's URL is pinned by a root no row names
	CodeUnpinFailed      = "unpin_failed"        // pin/rm failed; retried
	CodeWalkFailed       = "walk_failed"         // listing the DAG failed; retried
	CodeBlockRmFailed    = "block_rm_failed"     // the node kept a block for a reason the sweep cannot clear; retried
)

// blockRmBatch bounds one block/rm call.
const blockRmBatch = 256

// MaxHealPerPass bounds how many pinned rows one sweep withdraws to heal a
// shared block. A healed video did nothing wrong and the enroller re-reads its
// whole tree (charged to the enrolment budget like any enrolment), so a large
// overlap is spread over passes; the withdrawn video waits withdrawing. Rows
// sharing the withdrawn root count against it but are never held back: the
// one pin both used is already gone.
const MaxHealPerPass = 4

// SweepLedger is the slice of the generated queries the sweep uses.
type SweepLedger interface {
	ListReferencePinsByState(ctx context.Context, arg sqlcgen.ListReferencePinsByStateParams) ([]sqlcgen.IpfsReferencePin, error)
	ListReferencePinsLeavingGate(ctx context.Context, lim int32) ([]sqlcgen.IpfsReferencePin, error)
	ListEnrollingReferencePinsWithRoot(ctx context.Context, lim int32) ([]sqlcgen.IpfsReferencePin, error)
	ListHeldReferencePinsByRoot(ctx context.Context, rootCid string) ([]sqlcgen.IpfsReferencePin, error)
	SetReferencePinState(ctx context.Context, arg sqlcgen.SetReferencePinStateParams) (int64, error)
	ReferenceEnrollEpochHeld(ctx context.Context, epoch int64) (bool, error)
}

// SweepNode is the node calls the sweep makes (*kubo.Client). None walks a DAG
// or opens a block's children: Links reads one dag-pb node's own block.
type SweepNode interface {
	PinRm(ctx context.Context, root string) error
	Links(ctx context.Context, node string) ([]string, error)
	BlockRm(ctx context.Context, cids []string) (map[string]string, error)
	FilestoreLs(ctx context.Context, id string) ([]kubo.FilestoreEntry, error)
}

type Sweeper struct {
	l       SweepLedger
	n       SweepNode
	lock    Lock
	maxHeal int
	rmBatch int
	epoch   int64 // set per pass
}

// NewSweeper builds the sweep. lock is the single-enroller lock the loop holds:
// the sweep re-confirms it before every destructive node call.
func NewSweeper(l SweepLedger, n SweepNode, lock Lock) *Sweeper {
	return &Sweeper{l: l, n: n, lock: lock, maxHeal: MaxHealPerPass, rmBatch: blockRmBatch}
}

// SweepReport is what one sweep did. Pending rows stay withdrawing and are
// retried next pass; Healed rows were withdrawn to repair a shared block.
type SweepReport struct {
	Withdrawn, Pending, Healed int
}

// Pass moves up to batch pinned rows that left the gate, and up to batch
// enrolments interrupted after recording a root, to withdrawing, then withdraws
// up to batch withdrawing rows (and up to maxHeal rows it heals on the way).
// epoch is the lock tenure's fencing token (Loop.Fence): a fenced state change
// ends the sweep with ErrFenced. Node calls are not fenced (LockKey); guard
// re-checks the lock and the epoch before each destructive one.
func (s *Sweeper) Pass(ctx context.Context, epoch int64, batch int32) (SweepReport, error) {
	var rep SweepReport
	s = &Sweeper{l: s.l, n: s.n, lock: s.lock, maxHeal: s.maxHeal, rmBatch: s.rmBatch, epoch: epoch}
	leaving, err := s.l.ListReferencePinsLeavingGate(ctx, batch)
	if err != nil {
		return rep, fmt.Errorf("withdraw: leaving: %w", err)
	}
	for _, p := range leaving {
		if _, err := s.set(ctx, p.ID, "pinned", "withdrawing", CodeLeftGate); err != nil {
			return rep, err
		}
	}
	// The sweep runs under the single-enroller lock and never beside a pass, so
	// an enrolling row with a root is a leftover of an interrupted one (its
	// blocks, even a pin, may be on the node). Enroller.Pass would withdraw it
	// too (failInterrupted); taking it here does not wait for that.
	interrupted, err := s.l.ListEnrollingReferencePinsWithRoot(ctx, batch)
	if err != nil {
		return rep, fmt.Errorf("withdraw: interrupted: %w", err)
	}
	for _, p := range interrupted {
		if _, err := s.set(ctx, p.ID, "enrolling", "withdrawing", CodeInterrupted); err != nil {
			return rep, err
		}
	}
	queue, err := s.l.ListReferencePinsByState(ctx, sqlcgen.ListReferencePinsByStateParams{State: "withdrawing", Lim: batch})
	if err != nil {
		return rep, fmt.Errorf("withdraw: withdrawing: %w", err)
	}
	done := map[int64]bool{}
	for i := 0; i < len(queue); i++ {
		p := queue[i]
		if done[p.ID] || p.RootCid == nil {
			continue
		}
		done[p.ID] = true
		heal, same, code, err := s.withdraw(ctx, p)
		if err != nil {
			s.toBack(ctx, p, code)
			return rep, err
		}
		// Oldest rows first, so the cap's choice does not depend on map order.
		slices.SortFunc(heal, func(x, y sqlcgen.IpfsReferencePin) int { return cmp.Compare(x.ID, y.ID) })
		if room := max(s.maxHeal-rep.Healed, 0); len(heal) > room {
			// p keeps its shared_block code and stays withdrawing for a later pass.
			heal = heal[:room]
		}
		retry := false
		for i, h := range append(heal, same...) {
			if moved, err := s.set(ctx, h.ID, "pinned", "withdrawing", CodeSharedBlock); err != nil {
				return rep, err
			} else if moved {
				rep.Healed++
				h.State, h.LastErrorCode = "withdrawing", CodeSharedBlock
				queue, retry = append(queue, h), retry || i < len(heal)
			}
		}
		rows := append([]sqlcgen.IpfsReferencePin{p}, same...)
		if retry && code == CodeSharedBlock {
			// Kubo names one "pinned via" root per refused block, and a healed
			// row re-added before the block is gone borrows it through p's URL
			// again. So p retries its refused blocks after the healed rows, in
			// this pass: each retry follows a new heal, so at most maxHeal.
			delete(done, p.ID)
			queue, rows = append(queue, p), same
		}
		to, reason := "withdrawn", p.LastErrorCode
		if code != "" {
			to, reason = "withdrawing", code
		}
		// A row with the same root has exactly this DAG: it ends with this one.
		for _, row := range rows {
			if row.ID != p.ID {
				done[row.ID], reason = true, CodeSharedBlock
			}
			if _, err := s.set(ctx, row.ID, "withdrawing", to, reason); err != nil {
				return rep, err
			}
			if to == "withdrawn" {
				rep.Withdrawn++
			} else {
				rep.Pending++
			}
		}
	}
	return rep, nil
}

// withdraw removes p's pin and blocks. It returns the pinned rows to heal
// (they read a block through the group's origin URLs), the other pinned or
// withdrawing rows sharing p's root, and a code when p must stay withdrawing.
//
// A same-root group is one DAG behind one pin, and a block in it may be stored
// under any member's URL (whichever added it first). So the group's URLs are
// all p's own, and the group finishes together: a twin that finished alone
// would leave a borrower reading through a member's refused URL for good.
func (s *Sweeper) withdraw(ctx context.Context, p sqlcgen.IpfsReferencePin) (heal, same []sqlcgen.IpfsReferencePin, code string, err error) {
	root := *p.RootCid
	group, err := s.l.ListHeldReferencePinsByRoot(ctx, root)
	if err != nil {
		return nil, nil, "", fmt.Errorf("withdraw: same root: %w", err)
	}
	owners := []string{p.VideoID.String()}
	for _, row := range group {
		if row.ID != p.ID {
			same, owners = append(same, row), append(owners, row.VideoID.String())
		}
	}
	// Walk before unpinning, while every block is still held.
	nodes, leaves, err := s.walk(ctx, root)
	if err != nil {
		return nil, same, CodeWalkFailed, ctx.Err()
	}
	if err := s.guard(ctx); err != nil {
		return nil, same, "", err
	}
	if err := s.n.PinRm(ctx, root); err != nil && !strings.Contains(err.Error(), "not pinned") {
		return nil, same, CodeUnpinFailed, ctx.Err()
	}
	// Leaves first. Nodes only once every leaf is gone, children before parents
	// and the root last: a retry must still be able to walk to every leaf a
	// failed removal left behind, and a node missing on that walk then means
	// its whole subtree is already gone.
	if heal, code, err = s.remove(ctx, owners, leaves); err != nil || code != "" {
		return heal, same, code, err
	}
	slices.Reverse(nodes)
	heal, code, err = s.remove(ctx, owners, nodes)
	return heal, same, code, err
}

// remove deletes ids from the node in batches. A refusal is done when the
// block is gone or another root holds it under its own reference; a block
// another pinned video reads through an owner's origin URL names that video to
// heal. owners are the video ids of p's same-root group.
func (s *Sweeper) remove(ctx context.Context, owners []string, ids []string) (heal []sqlcgen.IpfsReferencePin, code string, err error) {
	refused, vias := map[string]string{}, map[string]bool{}
	for batch := range slices.Chunk(ids, s.rmBatch) {
		if err := s.guard(ctx); err != nil {
			return nil, "", err
		}
		r, err := s.n.BlockRm(ctx, batch)
		if err != nil {
			return nil, CodeBlockRmFailed, ctx.Err()
		}
		for id, why := range r {
			refused[id] = why
		}
	}
	for id, why := range refused {
		via, shared := strings.CutPrefix(why, "pinned via ")
		switch {
		case missing(why, id):
		case shared && kubo.IsDagPB(id):
			// A dag-pb node is stored on the node, never read from an origin.
		case shared:
			entries, err := s.n.FilestoreLs(ctx, id)
			if err != nil {
				code = CodeBlockRmFailed
				continue
			}
			if !slices.ContainsFunc(entries, func(e kubo.FilestoreEntry) bool { return owned(e.FilePath, owners) }) {
				continue // the other video's own copy or reference: not the group's to remove
			}
			// The other video reads this block through p's URL, which the origin
			// now refuses: withdraw it too, so the enroller re-adds it with its
			// own URLs. p finishes once that has removed the block.
			if ipfs.ValidateCID(via) != nil {
				code = CodeBlockRmFailed
				continue
			}
			if vias[via] {
				continue // one lookup per root: its rows are already to heal, or none
			}
			vias[via] = true
			rows, err := s.l.ListHeldReferencePinsByRoot(ctx, via)
			if err != nil {
				return nil, "", fmt.Errorf("withdraw: pinned via: %w", err)
			}
			if len(rows) == 0 {
				if code == "" {
					code = CodeSharedBlockNoRow
				}
				continue
			}
			code = CodeSharedBlock // a withdrawing row there removes its own pin; wait for it
			for _, row := range rows {
				if row.State == "pinned" {
					heal = append(heal, row)
				}
			}
		default:
			code = CodeBlockRmFailed
		}
	}
	return heal, code, nil
}

// owned reports whether a filestore path is one of the owners' origin URLs.
func owned(path string, owners []string) bool {
	return slices.ContainsFunc(owners, func(v string) bool {
		return strings.HasPrefix(path, ipfsreference.OriginBase+"/v1/references/"+v+"/")
	})
}

// walk lists root's DAG one dag-pb node at a time and never opens a raw leaf.
func (s *Sweeper) walk(ctx context.Context, root string) (nodes, leaves []string, err error) {
	seen := map[string]bool{root: true}
	for queue := []string{root}; len(queue) > 0; queue = queue[1:] {
		nodes = append(nodes, queue[0])
		links, err := s.n.Links(ctx, queue[0])
		if errors.Is(err, kubo.ErrBlockNotFound) {
			// Removed by an earlier, interrupted sweep, which removes nodes only
			// after every leaf: the subtree is gone. A missing root: all of it.
			nodes = nodes[:len(nodes)-1]
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		for _, l := range links {
			if seen[l] {
				continue
			}
			seen[l] = true
			if kubo.IsDagPB(l) {
				queue = append(queue, l)
			} else {
				leaves = append(leaves, l)
			}
		}
	}
	return nodes, leaves, nil
}

// missing reports whether msg is Kubo's own not-found for exactly the block
// id: go-ipld-format's ErrNotFound, "ipld: could not find <cid>", which an
// offline block/rm returns for a block the node does not hold. Any other
// failure, whatever its text, is not proof the block is gone.
func missing(msg, id string) bool {
	return strings.HasSuffix(msg, "could not find "+id)
}

// toBack re-records a row whose removal ran out of time, moving it behind the
// rows waiting with it (oldest updated_at first), so a removal that keeps
// stalling cannot take every pass's share. Only on a deadline; fenced.
func (s *Sweeper) toBack(ctx context.Context, p sqlcgen.IpfsReferencePin, code string) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return
	}
	if code == "" {
		code = p.LastErrorCode
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if s.lock == nil {
		return
	}
	if held, err := s.lock.ConfirmHeld(wctx); err != nil || !held {
		return
	}
	_, _ = s.set(wctx, p.ID, "withdrawing", "withdrawing", code)
}

// guard runs before every destructive node call: the pass is still live, this
// process still holds the lock on its session, and the epoch is still this
// tenure's. A deposed enroller stops before its next unpin or block removal;
// the row stays withdrawing for the holder that replaced it.
func (s *Sweeper) guard(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.lock == nil {
		return errLockLost
	}
	if held, err := s.lock.ConfirmHeld(ctx); err != nil || !held {
		return errors.Join(errLockLost, err)
	}
	return fenced(ctx, s.l, s.epoch)
}

// set is a compare-and-set over SetReferencePinState; a stale view moves
// nothing and reports false.
func (s *Sweeper) set(ctx context.Context, id int64, from, to, code string) (bool, error) {
	n, err := s.l.SetReferencePinState(ctx, sqlcgen.SetReferencePinStateParams{ID: id, FromState: from, ToState: to,
		ErrorCode: code, Epoch: s.epoch})
	if err != nil {
		return false, fmt.Errorf("withdraw: %s -> %s: %w", from, to, err)
	}
	if n == 0 {
		return false, fenced(ctx, s.l, s.epoch)
	}
	return true, nil
}
