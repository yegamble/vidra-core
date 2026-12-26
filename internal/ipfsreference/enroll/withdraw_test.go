package enroll

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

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
// gone, and the row still finishes. Links is never called on a raw leaf (the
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
	r.k.refsErr[root] = errors.New("kubo: block/get returned HTTP 500: routing: not found")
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

// loseAfter answers "held" to the first n ConfirmHeld calls; after that it
// answers "not held", or with bump set, moves the ledger epoch on instead.
type loseAfter struct {
	*fakeLock
	n    int
	bump *fakeLedger
}

func (l *loseAfter) ConfirmHeld(context.Context) (bool, error) {
	if l.n--; l.n >= 0 || l.bump == nil {
		return l.n >= 0, nil
	}
	l.bump.mu.Lock()
	defer l.bump.mu.Unlock()
	l.bump.epoch++
	return true, nil
}

// A deposed enroller stops touching the node: the guard before the unpin and
// before every block/rm batch (here one block each) confirms the lock and the
// epoch. The row stays withdrawing and the next holder finishes it.
func TestSweepMakesNoNodeCallOnceTheLockIsLost(t *testing.T) {
	for _, tc := range []struct {
		heldFor int // checks passed: the unpin, then one batch each
		bump    bool
		want    error
	}{{0, false, errLockLost}, {2, false, errLockLost}, {0, true, ErrFenced}, {2, true, ErrFenced}} {
		r := newSweepRig(t)
		a := uuid.New()
		root := r.k.add(r.l, a, []string{"x1", "x2", "x3"})
		delete(r.l.view, a)
		lock := &loseAfter{fakeLock: r.lock, n: tc.heldFor}
		if tc.bump {
			lock.bump = r.l
		}
		s := NewSweeper(r.l, r.k, lock)
		s.rmBatch = 1
		_, err := s.Pass(context.Background(), r.l.epoch, 100)
		if left := len(r.k.referencing(a)); !errors.Is(err, tc.want) || r.k.pins[root] != (tc.heldFor == 0) ||
			left != 3-max(tc.heldFor-1, 0) || r.state(a) != "withdrawing" {
			t.Fatalf("%+v: sweep = %v, pinned %v, %d of 3 leaves left, %s", tc, err, r.k.pins[root], left, r.state(a))
		}
		if rep := r.pass(); rep.Withdrawn != 1 || len(r.k.blocks) != 0 {
			t.Fatalf("%+v: next holder: report %+v, blocks left %d", tc, rep, len(r.k.blocks))
		}
	}
}

// An enrolling row with a root is a leftover of an interrupted pass (only one
// enroller runs) and may hold blocks or a pin: the sweep withdraws it. A
// rootless one stored nothing a row names; the enroller fails it.
func TestSweepWithdrawsAnInterruptedEnrolmentWithARoot(t *testing.T) {
	r := newSweepRig(t)
	a, b := uuid.New(), uuid.New()
	root := r.k.add(r.l, a, []string{"a1"})
	r.l.pins[1].State = "enrolling"
	r.l.nextID++
	r.l.pins[2] = &sqlcgen.IpfsReferencePin{ID: 2, VideoID: b, MasterKey: dir(b, 1) + "master.m3u8", State: "enrolling"}
	if rep := r.pass(); rep.Withdrawn != 1 || r.state(a) != "withdrawn" || r.l.pin(a).LastErrorCode != CodeInterrupted ||
		r.k.pins[root] || len(r.k.blocks) != 0 || r.state(b) != "enrolling" {
		t.Fatalf("report %+v, row %s/%s, pinned %v, blocks %d, rootless %s", rep, r.state(a), r.l.pin(a).LastErrorCode,
			r.k.pins[root], len(r.k.blocks), r.state(b))
	}
}

// Refusals are de-duplicated before the cap (by "pinned via" root before the
// lookup, by row before counting), and the cap holds: three borrowers, cap 2.
// b and c, sharing three leaves each, are healed; d waits, and a with it. Each
// healed root is looked up once as "pinned via" and once for its own row.
func TestSweepDeduplicatesThenCapsHeals(t *testing.T) {
	r := newSweepRig(t)
	r.s.maxHeal = 2
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	r.k.add(r.l, a, []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "a1"})
	rb := r.k.add(r.l, b, []string{"s1", "s2", "s3", "b1"})
	rc := r.k.add(r.l, c, []string{"s4", "s5", "s6", "c1"})
	r.k.add(r.l, d, []string{"s7", "d1"})
	delete(r.l.view, a)
	if rep := r.pass(); rep.Healed != 2 || r.state(a) != "withdrawing" || r.state(d) != "pinned" ||
		r.l.rootLookups[rb] != 2 || r.l.rootLookups[rc] != 2 {
		t.Fatalf("report %+v, a %s, d %s, lookups %v", rep, r.state(a), r.state(d), r.l.rootLookups)
	}
	if r.pass(); r.state(a) != "withdrawn" || r.state(d) != "withdrawn" || len(r.k.referencing(a)) != 0 {
		t.Fatalf("a %s, d %s, blocks still read from a %v", r.state(a), r.state(d), r.k.referencing(a))
	}
}

// Two pinned videos read one block through the withdrawn video's URL. Kubo
// names one "pinned via" root per refusal, and a healed video re-added before
// the block is gone borrows it through that URL again (first adder wins). The
// sweep retries the refused blocks after each heal within the pass, so even if
// an enrolment pass re-added a healed row between sweeps (the candidates query
// holds a healed row back for the retry delay; this is the worst case) the
// withdrawal finishes and each borrower is re-read once.
func TestSweepConvergesWhenTwoVideosBorrowOneBlock(t *testing.T) {
	r := newSweepRig(t)
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	r.k.add(r.l, a, []string{"shared", "a1"})
	trees := map[uuid.UUID][]string{b: {"shared", "b1"}, c: {"shared", "c1"}}
	for v, leaves := range trees {
		r.k.add(r.l, v, leaves)
	}
	delete(r.l.view, a)
	readds := map[uuid.UUID]int{}
	for i := 0; i < 4 && r.state(a) != "withdrawn"; i++ {
		r.pass()
		for v, leaves := range trees {
			if r.state(v) == "withdrawn" {
				readds[v]++
				r.k.add(r.l, v, leaves)
			}
		}
	}
	if r.state(a) != "withdrawn" || len(r.k.referencing(a)) != 0 || readds[b] > 1 || readds[c] > 1 {
		t.Fatalf("a %s, blocks still read from a %v, re-reads %v", r.state(a), r.k.referencing(a), readds)
	}
}

// A same-root twin owns the withdrawn video's URLs as much as the video does,
// and finishes with it: with more borrowers than the cap the withdrawal waits
// over several passes, and the group must heal every borrower still reading
// through those URLs before either row ends withdrawn.
func TestSweepTwinDoesNotStrandABorrower(t *testing.T) {
	r := newSweepRig(t)
	r.s.maxHeal = 2
	a, twin := uuid.New(), uuid.New()
	leaves := []string{"x1", "x2", "x3", "a1"}
	r.k.add(r.l, a, leaves)
	r.k.add(r.l, twin, leaves)
	borrowers := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for i, b := range borrowers {
		r.k.add(r.l, b, []string{leaves[i], "own" + leaves[i]})
	}
	delete(r.l.view, a)
	for i := 0; i < 4; i++ {
		r.pass()
	}
	for _, v := range append(borrowers, a, twin) {
		if r.state(v) != "withdrawn" {
			t.Errorf("%v is %s", v, r.state(v))
		}
	}
	if len(r.k.referencing(a)) != 0 {
		t.Fatalf("blocks still read through a's URL: %v", r.k.referencing(a))
	}
}

// withdrawsCleanly runs n passes, then requires every owner withdrawn with no
// block left on the node under its URL (a reader still using one is stranded).
func (r *sweepRig) withdrawsCleanly(owners []uuid.UUID, n int) {
	r.t.Helper()
	for i := 0; i < n; i++ {
		r.pass()
	}
	for _, o := range owners {
		if r.state(o) != "withdrawn" || len(r.k.referencing(o)) != 0 {
			r.t.Fatalf("owner %s is %s; blocks still read through its URL: %v", o, r.state(o), r.k.referencing(o))
		}
	}
}

// group adds the same tree (one root) for each video, then one borrower per
// shared leaf, each reading it through the first adder's URL.
func (r *sweepRig) group(videos []uuid.UUID, shared int) {
	leaves := []string{"g1"}
	for i := 1; i <= shared; i++ {
		leaves = append(leaves, fmt.Sprintf("x%d", i))
	}
	for _, v := range videos {
		r.k.add(r.l, v, leaves)
	}
	for i := 1; i <= shared; i++ {
		r.k.add(r.l, uuid.New(), []string{fmt.Sprintf("x%d", i), fmt.Sprintf("own%d", i)})
	}
}

// The twin is older in the queue than the row whose URLs the borrowers use, so
// it runs first and must count those URLs as its own.
func TestSweepTwinOlderThanTheURLOwner(t *testing.T) {
	r := newSweepRig(t)
	a, twin := uuid.New(), uuid.New()
	r.group([]uuid.UUID{a, twin}, 6)
	pa, pt := r.l.pins[r.l.pin(a).ID], r.l.pins[r.l.pin(twin).ID]
	pa.State, pt.State = "withdrawing", "withdrawing"
	pt.UpdatedAt, pa.UpdatedAt = time.Now().Add(-time.Hour), time.Now()
	r.withdrawsCleanly([]uuid.UUID{a, twin}, 10)
}

// A three-way same-root group where a member other than the first adder
// leaves: the whole group withdraws, healing the borrowers of the first's URLs.
func TestSweepThreeWayGroupNonFirstMemberLeaves(t *testing.T) {
	r := newSweepRig(t)
	g := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	r.group(g, 7)
	delete(r.l.view, g[2])
	r.withdrawsCleanly(g, 10)
}

// a's block X is "pinned via" b, whose row is itself withdrawing (b's block Y
// is pinned via c); d also reads X through a's URL. a waits for b instead of
// treating X as healed, and the chain finishes with no reader stranded.
func TestSweepWaitsOnAWithdrawingViaRoot(t *testing.T) {
	r := newSweepRig(t)
	a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	r.k.add(r.l, a, []string{"X", "a1"})
	r.k.add(r.l, b, []string{"X", "Y", "b1"})
	r.k.add(r.l, c, []string{"Y", "Z", "c1"})
	r.k.add(r.l, d, []string{"X", "d1"})
	delete(r.l.view, a)
	delete(r.l.view, b)
	r.withdrawsCleanly([]uuid.UUID{a, b}, 10)
}

// A row whose removal ran out of time goes to the back of the queue, so a
// stalled removal cannot take every pass's whole share and starve the rows
// behind it.
func TestSweepSendsATimedOutRemovalToTheBack(t *testing.T) {
	r := newSweepRig(t)
	a, b := uuid.New(), uuid.New()
	r.k.stall[r.k.add(r.l, a, []string{"a1"})] = true
	r.k.add(r.l, b, []string{"b1"})
	delete(r.l.view, a)
	delete(r.l.view, b)
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err := r.s.Pass(ctx, r.l.epoch, 100)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("sweep %d = %v", i, err)
		}
	}
	if r.state(b) != "withdrawn" || r.state(a) != "withdrawing" {
		t.Fatalf("a %s, b %s; the row behind the stalled one never ran", r.state(a), r.state(b))
	}
}

// The timed-out re-record is a ledger write after the deadline: it confirms the
// lock first, and the epoch fences it. Lost lock or moved epoch: no change.
func TestSweepTimedOutReRecordNeedsTheLock(t *testing.T) {
	for _, bump := range []bool{false, true} {
		r := newSweepRig(t)
		a := uuid.New()
		r.k.stall[r.k.add(r.l, a, []string{"a1"})] = true
		delete(r.l.view, a)
		lock := &loseAfter{fakeLock: r.lock}
		if bump {
			lock.bump = r.l
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		s := NewSweeper(r.l, r.k, lock)
		_, err := s.Pass(ctx, r.l.epoch, 100)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || r.state(a) != "withdrawing" {
			t.Fatalf("bump %v: sweep = %v, %s", bump, err, r.state(a))
		}
		if r.l.pin(a).LastErrorCode != CodeLeftGate {
			t.Fatalf("bump %v: re-recorded without the lock: %s", bump, r.l.pin(a).LastErrorCode)
		}
	}
}

// The twin variant: a timed-out row is sent behind its same-root twin, which
// then runs first; the group still finishes with no borrower stranded.
func TestSweepTimedOutRowBehindItsTwinStrandsNobody(t *testing.T) {
	r := newSweepRig(t)
	r.s.maxHeal = 1
	a, twin, b1, b2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	root := r.k.add(r.l, a, []string{"x1", "x2", "a1"})
	r.k.add(r.l, twin, []string{"x1", "x2", "a1"})
	r.k.add(r.l, b1, []string{"x1", "b1"})
	r.k.add(r.l, b2, []string{"x2", "b2"})
	delete(r.l.view, a)
	r.k.stall[root] = true
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, _ = r.s.Pass(ctx, r.l.epoch, 100)
	cancel()
	delete(r.k.stall, root)
	for i := 0; i < 4; i++ {
		r.pass()
	}
	for _, v := range []uuid.UUID{a, twin, b1, b2} {
		if r.state(v) != "withdrawn" {
			t.Errorf("%v is %s", v, r.state(v))
		}
	}
	if len(r.k.referencing(a)) != 0 {
		t.Fatalf("blocks still read through a's URL: %v", r.k.referencing(a))
	}
}
