package enroll

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type sweepRig struct {
	t    *testing.T
	l    *fakeLedger
	k    *fakeKubo
	lock *fakeLock
	s    *Sweeper
}

func newSweepRig(t *testing.T) *sweepRig {
	r := &sweepRig{t: t, l: newFakeLedger(), k: newFakeKubo(t), lock: newFakeLock(true)}
	r.s = NewSweeper(r.l, r.k, r.lock)
	return r
}

func (r *sweepRig) pass() SweepReport {
	r.t.Helper()
	rep, err := r.s.Pass(context.Background(), r.l.epoch, 100)
	if err != nil {
		r.t.Fatalf("sweep: %v", err)
	}
	return rep
}

func (r *sweepRig) state(v uuid.UUID) string { return r.l.pin(v).State }

// A pinned video that leaves the gate ends withdrawn with no pin and none of
// its blocks on the node, and the walk never lists a raw leaf.
func TestSweepWithdrawsAVideoThatLeftTheGate(t *testing.T) {
	for name, leave := range map[string]func(r *sweepRig, v uuid.UUID){
		"left the view (private, unpublished, blocked, deleted, new generation)": func(r *sweepRig, v uuid.UUID) { delete(r.l.view, v) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newSweepRig(t)
			a, b := uuid.New(), uuid.New()
			root := r.k.add(r.l, a, []string{"a1", "a2"}, []string{"a3"})
			r.k.add(r.l, b, []string{"b1"})
			if rep := r.pass(); rep.Withdrawn != 0 {
				t.Fatalf("an eligible pin was withdrawn: %+v", rep)
			}
			leave(r, a)
			if rep := r.pass(); rep.Withdrawn != 1 {
				t.Fatalf("report = %+v", rep)
			}
			if r.state(a) != "withdrawn" || r.k.pins[root] || len(r.k.referencing(a)) != 0 {
				t.Fatalf("state %s, pinned %v, blocks left %v", r.state(a), r.k.pins[root], r.k.referencing(a))
			}
			if _, ok := r.k.blocks[root]; ok {
				t.Fatal("the root node is still on the node")
			}
			if r.state(b) != "pinned" || len(r.k.referencing(b)) != 1 {
				t.Fatal("the sweep touched an eligible video")
			}
		})
	}
}

// A row whose pin is already gone (a crash after pin/rm, or an interrupted
// enrolment that never pinned) is not stuck: "not pinned" is done.
func TestSweepTreatsNotPinnedAsDone(t *testing.T) {
	r := newSweepRig(t)
	a := uuid.New()
	root := r.k.add(r.l, a, []string{"a1"})
	delete(r.k.pins, root)
	r.l.pins[1].State = "withdrawing" // as the enroller leaves an interrupted row
	if rep := r.pass(); rep.Withdrawn != 1 || r.state(a) != "withdrawn" || len(r.k.referencing(a)) != 0 {
		t.Fatalf("report = %+v, state %s", rep, r.state(a))
	}
}

// A removal that fails leaves the row withdrawing with a reason; the next
// pass finishes it.
func TestSweepRetriesAFailedRemoval(t *testing.T) {
	r := newSweepRig(t)
	a := uuid.New()
	r.k.add(r.l, a, []string{"a1", "a2"})
	delete(r.l.view, a)
	leaf := cidOf(0x55, "a2")
	r.k.broken[leaf] = true
	if rep := r.pass(); rep.Pending != 1 || r.state(a) != "withdrawing" || r.l.pin(a).LastErrorCode != CodeBlockRmFailed {
		t.Fatalf("report = %+v, row %s/%s", rep, r.state(a), r.l.pin(a).LastErrorCode)
	}
	delete(r.k.broken, leaf)
	if rep := r.pass(); rep.Withdrawn != 1 || r.state(a) != "withdrawn" || len(r.k.referencing(a)) != 0 {
		t.Fatalf("retry report = %+v", rep)
	}
}

// Kubo keeps one URL per block. When the withdrawn video added a block first
// and another pinned video's tree reuses it, the other video reads that block
// through the withdrawn video's origin URL, which the origin now refuses. The
// sweep heals it: the other video is withdrawn too (so the enroller re-adds it
// with its own URLs), and the withdrawn video finishes on the next pass.
func TestSweepHealsAVideoThatBorrowedAWithdrawnBlock(t *testing.T) {
	r := newSweepRig(t)
	a, c := uuid.New(), uuid.New()
	r.k.add(r.l, a, []string{"shared", "a1"})
	r.k.add(r.l, c, []string{"shared", "c1"})
	delete(r.l.view, a)
	rep := r.pass()
	if rep.Healed != 1 || r.state(c) != "withdrawn" || r.l.pin(c).LastErrorCode != CodeSharedBlock {
		t.Fatalf("report = %+v; the borrowing video is %s/%s", rep, r.state(c), r.l.pin(c).LastErrorCode)
	}
	r.pass()
	if r.state(a) != "withdrawn" || len(r.k.referencing(a)) != 0 || len(r.k.referencing(c)) != 0 {
		t.Fatalf("a %s; blocks still read from a: %v, from c: %v", r.state(a), r.k.referencing(a), r.k.referencing(c))
	}
}

// The other way round: the withdrawn video borrowed a block the other video
// added first. The block stays (it is the other video's, by its own URL) and
// the other video stays pinned.
func TestSweepLeavesABlockTheOtherVideoOwns(t *testing.T) {
	r := newSweepRig(t)
	a, c := uuid.New(), uuid.New()
	r.k.add(r.l, c, []string{"shared", "c1"})
	r.k.add(r.l, a, []string{"shared", "a1"})
	delete(r.l.view, a)
	if rep := r.pass(); rep.Withdrawn != 1 || rep.Healed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if r.state(c) != "pinned" || len(r.k.referencing(c)) != 2 || len(r.k.referencing(a)) != 0 {
		t.Fatalf("c %s, c blocks %v, a blocks %v", r.state(c), r.k.referencing(c), r.k.referencing(a))
	}
}

// Byte-identical trees have one root and the node one pin for it, so removing
// the withdrawn video's pin removes the other's: the other is healed too.
func TestSweepHealsAVideoWithTheSameRoot(t *testing.T) {
	r := newSweepRig(t)
	a, c := uuid.New(), uuid.New()
	ra := r.k.add(r.l, a, []string{"same"})
	if rc := r.k.add(r.l, c, []string{"same"}); rc != ra {
		t.Fatal("fixture: identical trees must share a root")
	}
	delete(r.l.view, a)
	if rep := r.pass(); rep.Healed != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if r.state(a) != "withdrawn" || r.state(c) != "withdrawn" || len(r.k.blocks) != 0 {
		t.Fatalf("a %s, c %s, blocks left %d", r.state(a), r.state(c), len(r.k.blocks))
	}
}

// A sweep interrupted after removing every leaf and some nodes leaves a DAG
// the next walk cannot fully list; a missing node then means its subtree is
// gone, and the row still finishes. Refs is never called on a raw leaf (the
// fake fails the test if it is), and the sweep has no recursive call to make.
func TestSweepFinishesAfterAnInterruptedRemoval(t *testing.T) {
	r := newSweepRig(t)
	a := uuid.New()
	root := r.k.add(r.l, a, []string{"a1"}, []string{"a2"})
	delete(r.k.pins, root)
	for _, id := range append(r.k.links[root], cidOf(0x55, "a1"), cidOf(0x55, "a2")) {
		if id != r.k.links[root][1] {
			delete(r.k.blocks, id) // one file node survives, its leaf does not
		}
	}
	r.l.pins[1].State = "withdrawing"
	if rep := r.pass(); rep.Withdrawn != 1 || len(r.k.blocks) != 0 {
		t.Fatalf("report = %+v, blocks left %d", rep, len(r.k.blocks))
	}
	for _, id := range r.k.refsOn {
		if id == cidOf(0x55, "a1") || id == cidOf(0x55, "a2") {
			t.Fatal("listed a raw leaf")
		}
	}
}

// An open report does not withdraw a pinned video: anyone can file one, and
// the pinned video exposes nothing the public HLS path does not already serve
// (swarm and routing are off). Whether a post-enrolment report should withdraw
// is an open owner question.
func TestSweepDoesNotWithdrawOnAReport(t *testing.T) {
	r := newSweepRig(t)
	a := uuid.New()
	r.k.add(r.l, a, []string{"a1"})
	r.l.reports[a] = true
	if rep := r.pass(); rep.Withdrawn+rep.Pending != 0 || r.state(a) != "pinned" {
		t.Fatalf("report = %+v, state %s", rep, r.state(a))
	}
}

// Only Kubo's own not-found for exactly that block means "already gone". Any
// other failure listing the root, even one whose text says "not found",
// leaves the row withdrawing: ending it withdrawn would remove nothing.
func TestSweepDoesNotTakeAnyNotFoundAsTheRootGone(t *testing.T) {
	r := newSweepRig(t)
	a := uuid.New()
	root := r.k.add(r.l, a, []string{"a1"})
	delete(r.l.view, a)
	r.k.refsErr[root] = errors.New("kubo: refs: routing: not found")
	if rep := r.pass(); rep.Pending != 1 || r.l.pin(a).LastErrorCode != CodeWalkFailed {
		t.Fatalf("report = %+v, row %s/%s", rep, r.state(a), r.l.pin(a).LastErrorCode)
	}
	if len(r.k.referencing(a)) != 1 {
		t.Fatal("blocks were removed")
	}
}

// A block kept "pinned via" a root no ledger row names cannot be healed: the
// row waits with its own code. A malformed root in the refusal is not looked up.
func TestSweepSharedBlockWithNoPinnedRow(t *testing.T) {
	for name, tc := range map[string]struct {
		via  func(r *sweepRig) string
		code string
	}{
		"root with no row": {func(r *sweepRig) string { return "" }, CodeSharedBlockNoRow},
		"malformed root":   {func(r *sweepRig) string { return "../not-a-cid" }, CodeBlockRmFailed},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSweepRig(t)
			a := uuid.New()
			r.k.add(r.l, a, []string{"shared", "a1"})
			// A pin the ledger does not know holds the shared block.
			other := cidOf(0x70, "unledgered")
			r.k.blocks[other], r.k.links[other], r.k.pins[other] = "", []string{cidOf(0x55, "shared")}, true
			r.k.viaOverride = tc.via(r)
			delete(r.l.view, a)
			if rep := r.pass(); rep.Pending != 1 || rep.Healed != 0 || r.l.pin(a).LastErrorCode != tc.code {
				t.Fatalf("report = %+v, code %s", rep, r.l.pin(a).LastErrorCode)
			}
		})
	}
}

// loseAfter answers "held" to the first n ConfirmHeld calls, then "not held";
// bump, when set, also moves the ledger epoch on at that point instead.
type loseAfter struct {
	*fakeLock
	n    int
	bump *fakeLedger
}

func (l *loseAfter) ConfirmHeld(ctx context.Context) (bool, error) {
	if l.n--; l.n >= 0 {
		return true, nil
	}
	if l.bump != nil {
		l.bump.mu.Lock()
		l.bump.epoch++
		l.bump.mu.Unlock()
		return true, nil
	}
	return false, nil
}

// A deposed enroller stops touching the node: before every pin removal and
// every block removal the sweep confirms the lock on its session and the
// ledger epoch. Once either is gone it makes no further node call, the row
// stays withdrawing, and the next holder's pass finishes it.
func TestSweepMakesNoNodeCallOnceTheLockIsLost(t *testing.T) {
	for name, tc := range map[string]struct {
		heldFor int // ConfirmHeld calls answered "held"
		bump    bool
		want    error
	}{
		"lost before the unpin":          {0, false, errLockLost},
		"lost between unpin and blocks":  {1, false, errLockLost},
		"epoch moved before the unpin":   {0, true, ErrFenced},
		"epoch moved between the two rm": {1, true, ErrFenced},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSweepRig(t)
			a := uuid.New()
			root := r.k.add(r.l, a, []string{"a1", "a2"})
			delete(r.l.view, a)
			lock := &loseAfter{fakeLock: r.lock, n: tc.heldFor}
			if tc.bump {
				lock.bump = r.l
			}
			r.s = NewSweeper(r.l, r.k, lock)
			blocks := len(r.k.blocks)
			if _, err := r.s.Pass(context.Background(), r.l.epoch, 100); !errors.Is(err, tc.want) {
				t.Fatalf("sweep = %v, want %v", err, tc.want)
			}
			if r.k.pins[root] != (tc.heldFor == 0) || len(r.k.blocks) != blocks {
				t.Fatalf("pinned %v, blocks %d of %d: a node call ran after the lock was lost", r.k.pins[root], len(r.k.blocks), blocks)
			}
			if r.state(a) != "withdrawing" {
				t.Fatalf("state = %s", r.state(a))
			}
			r.s = NewSweeper(r.l, r.k, r.lock)
			if rep := r.pass(); rep.Withdrawn != 1 || len(r.k.blocks) != 0 {
				t.Fatalf("next holder: report %+v, blocks left %d", rep, len(r.k.blocks))
			}
		})
	}
}

// An enrolment interrupted after it recorded a root (a crash, a cancelled pass,
// an error before the last look) may have stored blocks or even a pin. Only one
// enroller runs, so at sweep time such a row is a leftover: the sweep withdraws
// it. A rootless one stored nothing a row can name and is the enroller's to fail.
func TestSweepWithdrawsAnInterruptedEnrolmentWithARoot(t *testing.T) {
	r := newSweepRig(t)
	a, b := uuid.New(), uuid.New()
	root := r.k.add(r.l, a, []string{"a1"})
	delete(r.l.view, a)
	r.l.pins[1].State = "enrolling"
	r.l.nextID++
	r.l.pins[2] = &sqlcgen.IpfsReferencePin{ID: 2, VideoID: b, MasterKey: dir(b, 1) + "master.m3u8", State: "enrolling"}
	if rep := r.pass(); rep.Withdrawn != 1 || r.state(a) != "withdrawn" || r.l.pin(a).LastErrorCode != CodeInterrupted {
		t.Fatalf("report %+v, row %s/%s", rep, r.state(a), r.l.pin(a).LastErrorCode)
	}
	if r.k.pins[root] || len(r.k.blocks) != 0 || r.state(b) != "enrolling" {
		t.Fatalf("pinned %v, blocks %d, rootless row %s", r.k.pins[root], len(r.k.blocks), r.state(b))
	}
}

// Healing withdraws a pinned video that did nothing wrong and the enroller
// then re-reads its whole tree, so one pass heals at most maxHeal rows. The
// withdrawn video waits (still withdrawing, its borrowed block still on the
// node, but no longer served by the origin) and later passes finish it.
func TestSweepCapsHowManyRowsOnePassHeals(t *testing.T) {
	r := newSweepRig(t)
	r.s.maxHeal = 1
	a := uuid.New()
	r.k.add(r.l, a, []string{"s1", "s2", "a1"})
	borrowers := []uuid.UUID{uuid.New(), uuid.New()}
	r.k.add(r.l, borrowers[0], []string{"s1", "b1"})
	r.k.add(r.l, borrowers[1], []string{"s2", "c1"})
	delete(r.l.view, a)
	if rep := r.pass(); rep.Healed != 1 || r.state(a) != "withdrawing" || r.l.pin(a).LastErrorCode != CodeSharedBlock {
		t.Fatalf("report %+v, a %s/%s", rep, r.state(a), r.l.pin(a).LastErrorCode)
	}
	if got := []string{r.state(borrowers[0]), r.state(borrowers[1])}; !slices.Contains(got, "pinned") || !slices.Contains(got, "withdrawn") {
		t.Fatalf("borrowers %v; exactly one may be healed", got)
	}
	for i := 0; i < 3; i++ {
		r.pass()
	}
	if r.state(a) != "withdrawn" || r.state(borrowers[0]) != r.state(borrowers[1]) || len(r.k.referencing(a)) != 0 {
		t.Fatalf("a %s, borrowers %s/%s, blocks still read from a: %v", r.state(a), r.state(borrowers[0]),
			r.state(borrowers[1]), r.k.referencing(a))
	}
}
