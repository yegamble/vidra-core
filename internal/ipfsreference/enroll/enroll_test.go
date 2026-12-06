package enroll

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/ipfsreference/kubo"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

const (
	master  = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720\n720p/playlist.m3u8\n"
	variant = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg_00000.ts\n#EXTINF:6.0,\nseg_00001.ts\n#EXT-X-ENDLIST\n"
	segSize = 40 << 10 // above tree.TinyMaxBytes: added by reference only
)

type rig struct {
	t   *testing.T
	l   *fakeLedger
	s   *fakeStorage
	n   *fakeNode
	e   *Enroller
	set Settings
}

func newRig(t *testing.T) *rig {
	r := &rig{t: t, l: newFakeLedger(), s: &fakeStorage{objects: map[string][]byte{}}, n: &fakeNode{},
		set: Settings{HoldbackDays: 7, DailyBudgetBytes: 1 << 30, RetryFailedAfter: time.Hour,
			RetryPermanentAfter: 7 * 24 * time.Hour, Batch: 10}}
	r.e = New(r.l, r.s, r.n)
	return r
}

func dir(v uuid.UUID, gen int) string { return fmt.Sprintf("streaming-playlists/%s/r%d/", v, gen) }

// video stores a closed MPEG-TS tree for v's generation 1, puts it in the view
// and offers it as a candidate. It returns the master key.
func (r *rig) video(v uuid.UUID) string {
	d := dir(v, 1)
	r.s.objects[d+"master.m3u8"] = []byte(master)
	r.s.objects[d+"720p/playlist.m3u8"] = []byte(variant)
	r.s.objects[d+"720p/seg_00000.ts"] = make([]byte, segSize)
	r.s.objects[d+"720p/seg_00001.ts"] = make([]byte, segSize)
	// Outside the generation: never listed, never added.
	r.s.objects[dir(v, 0)+"master.m3u8"] = []byte(master)
	r.l.playlists[v] = sqlcgen.StreamingPlaylist{VideoID: v, MasterKey: d + "master.m3u8", State: "ready", Format: media.HLSFormatTS}
	r.l.view[v] = d + "master.m3u8"
	r.l.since[v] = time.Now().AddDate(0, 0, -30)
	r.l.offer = append(r.l.offer, sqlcgen.ListReferenceEnrolmentCandidatesRow{VideoID: v, MasterKey: d + "master.m3u8"})
	return d + "master.m3u8"
}

func (r *rig) pass() Report {
	r.t.Helper()
	rep, err := r.e.Pass(context.Background(), r.set)
	if err != nil {
		r.t.Fatalf("Pass: %v", err)
	}
	return rep
}

func (r *rig) wantState(v uuid.UUID, state, code string) {
	r.t.Helper()
	if p := r.l.pin(v); p.State != state || p.LastErrorCode != code {
		r.t.Fatalf("row = %q/%q, want %q/%q", p.State, p.LastErrorCode, state, code)
	}
}

func TestPassEnrolsACandidate(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	if rep := r.pass(); rep.Pinned != 1 || rep.Degraded {
		t.Fatalf("report = %+v", rep)
	}
	r.wantState(v, "pinned", "")
	p := r.l.pin(v)
	if p.RootCid == nil || len(r.n.pinned) != 1 || r.n.pinned[0] != *p.RootCid {
		t.Fatalf("pinned %v, recorded root %v", r.n.pinned, p.RootCid)
	}
	// Only the generation's own directory is listed (recursively: its 720p/
	// files are in the tree).
	if !slices.Equal(r.s.listed, []string{dir(v, 1)}) {
		t.Fatalf("listed %q, want only %q", r.s.listed, dir(v, 1))
	}
	if !slices.Equal(r.n.copies[0], []string{"720p/playlist.m3u8", "master.m3u8"}) ||
		!slices.Equal(r.n.adds[0], []string{"720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00001.ts", "master.m3u8"}) {
		t.Fatalf("copy-added %v, added %v", r.n.copies, r.n.adds)
	}
	if len(r.l.objects) != 4 {
		t.Fatalf("recorded %d objects, want 4", len(r.l.objects))
	}
	for _, o := range r.l.objects {
		if o.Sha256 != nil {
			t.Fatalf("object %s recorded hash %q; core holds none, so it must be NULL", o.RelPath, *o.Sha256)
		}
	}
	// Enrolment reads count against the shared daily budget, never as viewer
	// (gateway) bytes.
	want := int64(len(master) + len(variant) + 2*segSize)
	if r.l.budget["enrolment"] != want || r.l.budget["gateway"] != 0 {
		t.Fatalf("budget = %v, want enrolment %d", r.l.budget, want)
	}
}

// The playlists the node receives are the bytes CheckReferences approved:
// each is read from storage once, so a playlist rewritten after the check
// cannot reach the node.
func TestPassAddsThePlaylistBytesItChecked(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	key := dir(v, 1) + "720p/playlist.m3u8"
	r.s.onOpen = func(k string) {
		if k == key {
			r.s.mu.Lock()
			r.s.objects[k] = []byte(strings.Replace(variant, "seg_00001.ts", "https://example.com/x.ts", 1))
			r.s.mu.Unlock()
		}
	}
	r.pass()
	r.wantState(v, "pinned", "")
	if string(r.n.got["720p/playlist.m3u8"]) != variant || r.s.opened[key] != 1 {
		t.Fatalf("node got %q after %d reads of the playlist", r.n.got["720p/playlist.m3u8"], r.s.opened[key])
	}
}

// One unprocessable candidate ends in a failed row and the rest of the list
// still enrols; the failed row is retried, through the candidates query and
// the insert's re-arm, only after the retry delay.
func TestPassEndsEveryCandidateInARow(t *testing.T) {
	r := newRig(t)
	bad, good := uuid.New(), uuid.New()
	r.video(bad)
	r.video(good)
	delete(r.s.objects, dir(bad, 1)+"720p/seg_00001.ts")
	if rep := r.pass(); rep.Pinned != 1 || rep.Failed != 1 {
		t.Fatalf("report = %+v", rep)
	}
	r.wantState(bad, "failed", CodeDanglingReference)
	r.wantState(good, "pinned", "")
	if rep := r.pass(); rep.Pinned+rep.Failed != 0 {
		t.Fatalf("a failed row was retried inside the delay: %+v", rep)
	}
	r.s.objects[dir(bad, 1)+"720p/seg_00001.ts"] = make([]byte, segSize)
	r.l.age(bad, 8*24*time.Hour) // dangling_reference waits the permanent delay
	if rep := r.pass(); rep.Pinned != 1 {
		t.Fatalf("retry report = %+v", rep)
	}
	r.wantState(bad, "pinned", "")
}

// Every refusal is a failed row whose code an admin page can show, and none
// reaches the node.
func TestPassRecordsEachRefusal(t *testing.T) {
	for code, spoil := range map[string]func(r *rig, v uuid.UUID){
		CodeTooManyObjects: func(r *rig, v uuid.UUID) {
			for i := range 10001 {
				r.s.objects[fmt.Sprintf("%s720p/seg_%05d.ts", dir(v, 1), i)] = []byte{1}
			}
		},
		CodeUnreferenced:      func(r *rig, v uuid.UUID) { r.s.objects[dir(v, 1)+"720p/seg_00002.ts"] = []byte{1} },
		CodeDanglingReference: func(r *rig, v uuid.UUID) { delete(r.s.objects, dir(v, 1)+"720p/seg_00000.ts") },
		CodeIncomplete: func(r *rig, v uuid.UUID) {
			delete(r.s.objects, dir(v, 1)+"720p/seg_00000.ts")
			delete(r.s.objects, dir(v, 1)+"720p/seg_00001.ts")
		},
		CodeGenerationChanged: func(r *rig, v uuid.UUID) {
			sp := r.l.playlists[v]
			sp.MasterKey = dir(v, 2) + "master.m3u8"
			r.l.playlists[v] = sp
		},
		CodeSharedMaster: func(r *rig, v uuid.UUID) {
			other := uuid.New()
			r.l.nextID++
			r.l.pins[r.l.nextID] = &sqlcgen.IpfsReferencePin{ID: r.l.nextID, VideoID: other, MasterKey: r.l.view[v], State: "pinned"}
		},
	} {
		t.Run(code, func(t *testing.T) {
			r := newRig(t)
			v := uuid.New()
			r.video(v)
			spoil(r, v)
			if rep := r.pass(); rep.Failed != 1 {
				t.Fatalf("report = %+v", rep)
			}
			r.wantState(v, "failed", code)
			if len(r.n.copies)+len(r.n.adds)+len(r.n.pinned) != 0 {
				t.Fatal("a refused tree reached the node")
			}
		})
	}
}

// The last look, after the add and before pinning, re-asks the whole
// enrolment gate: a new transcode, leaving the view, a report opened or the
// clock restarted during a long add all stop the pin. The root is recorded and
// the row withdrawn, so the sweep can remove the blocks the add stored.
func TestPassDoesNotPinWhatLostEligibilityDuringTheAdd(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(r *rig, v uuid.UUID)
		code   string
	}{
		"new transcode": {func(r *rig, v uuid.UUID) {
			sp := r.l.playlists[v]
			sp.MasterKey = dir(v, 2) + "master.m3u8"
			r.l.playlists[v] = sp
			r.l.view[v] = sp.MasterKey
		}, CodeGenerationChanged},
		"left the view":   {func(r *rig, v uuid.UUID) { delete(r.l.view, v) }, CodeGenerationChanged},
		"report opened":   {func(r *rig, v uuid.UUID) { r.l.reports[v] = true }, CodeNoLongerEligible},
		"clock restarted": {func(r *rig, v uuid.UUID) { r.l.since[v] = time.Now() }, CodeNoLongerEligible},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			v := uuid.New()
			r.video(v)
			r.n.onAdd = func() { tc.change(r, v) }
			if rep := r.pass(); rep.Pinned != 0 || rep.Failed != 1 {
				t.Fatalf("report = %+v", rep)
			}
			r.wantState(v, "withdrawing", tc.code)
			if len(r.n.pinned) != 0 {
				t.Fatal("pinned a tree that lost eligibility")
			}
			if p := r.l.pin(v); p.RootCid == nil || *p.RootCid != "bafyroot" {
				t.Fatal("no root recorded: the sweep could not remove the added blocks")
			}
		})
	}
}

// A failed nocopy add fails the row; it never falls back to a copy add of the
// whole tree (spec §6.5).
func TestPassFailedAddDoesNotFallBackToCopy(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	r.n.addErr = errors.New("kubo: add did not complete the tree")
	r.pass()
	r.wantState(v, "failed", CodeAddFailed)
	if len(r.n.copies) != 1 || len(r.n.adds) != 1 || len(r.n.pinned) != 0 {
		t.Fatalf("copies %v, adds %v, pins %v", r.n.copies, r.n.adds, r.n.pinned)
	}
}

// A pin failure after the root is recorded cannot be "failed" (the root may be
// pinned); the row goes to withdrawing so the sweep removes it.
func TestPassPinFailureWithdraws(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	r.n.pinErr = errors.New("pin/add: timeout")
	r.pass()
	r.wantState(v, "withdrawing", CodePinFailed)
	if r.l.pin(v).RootCid == nil {
		t.Fatal("no root recorded before the pin call")
	}
}

// The budget is the shared enrolment+swarm ceiling: when it cannot cover the
// next tree the pass stops (degraded) before writing anything, and the next
// pass, with budget, enrols. Exhaustion never fails a row.
func TestPassStopsAtTheDailyBudget(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	r.l.budget["swarm"] = r.set.DailyBudgetBytes - segSize
	if rep := r.pass(); !rep.Degraded || rep.Pinned+rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if len(r.l.pins) != 0 || len(r.n.copies)+len(r.n.adds) != 0 {
		t.Fatal("an over-budget pass wrote a row or reached the node")
	}
	r.l.budget["swarm"] = r.set.DailyBudgetBytes
	listed := len(r.s.listed)
	if rep := r.pass(); !rep.Degraded || len(r.s.listed) != listed {
		t.Fatalf("an exhausted budget still listed storage: %+v", rep)
	}
	r.l.budget = map[string]int64{"gateway": 1 << 40} // viewer bytes do not count
	if rep := r.pass(); rep.Pinned != 1 || rep.Degraded {
		t.Fatalf("report = %+v", rep)
	}
}

// A tree larger than the whole daily budget could never enrol and would stop
// every pass behind it, so it is refused, not waited for.
func TestPassRefusesATreeLargerThanTheDailyBudget(t *testing.T) {
	r := newRig(t)
	big, small := uuid.New(), uuid.New()
	r.video(big)
	r.video(small)
	r.set.DailyBudgetBytes = 3 * segSize
	r.s.objects[dir(big, 1)+"720p/seg_00000.ts"] = make([]byte, 3*segSize)
	if rep := r.pass(); rep.Degraded || rep.Pinned != 1 {
		t.Fatalf("report = %+v", rep)
	}
	r.wantState(big, "failed", CodeOverDailyBudget)
}

// A rootless enrolling row at the start of a pass was interrupted (one
// enroller runs at a time); it is failed so the retry re-arms it.
func TestPassFailsInterruptedEnrolments(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.l.pins[1] = &sqlcgen.IpfsReferencePin{ID: 1, VideoID: v, MasterKey: dir(v, 1) + "master.m3u8", State: "enrolling"}
	r.l.nextID = 1
	r.pass()
	r.wantState(v, "failed", CodeInterrupted)
}

// The retry delays have floors: an unbounded retry of a row that never
// succeeds re-reads its tree on every pass.
func TestPassRefusesARetryDelayBelowTheFloor(t *testing.T) {
	for _, set := range []Settings{
		{DailyBudgetBytes: 1, RetryFailedAfter: time.Hour - time.Second, RetryPermanentAfter: 7 * 24 * time.Hour},
		{DailyBudgetBytes: 1, RetryFailedAfter: time.Hour, RetryPermanentAfter: time.Hour},
		// Only the permanent >= failed guard catches this one.
		{DailyBudgetBytes: 1, RetryFailedAfter: 48 * time.Hour, RetryPermanentAfter: 24 * time.Hour},
	} {
		if _, err := newRig(t).e.Pass(context.Background(), set); err == nil {
			t.Fatalf("Pass accepted %+v", set)
		}
	}
}

// A large tree that keeps failing reads its bytes once per retry delay, not
// once per pass, and never holds back the rest of the list. A refusal that
// cannot heal until the video changes waits the much longer permanent delay.
func TestPassRetriesAFailingLargeTreeOnlyAfterItsDelay(t *testing.T) {
	r := newRig(t)
	big, broken, small := uuid.New(), uuid.New(), uuid.New()
	r.video(big)
	r.video(broken)
	r.video(small)
	r.s.objects[dir(big, 1)+"720p/seg_00000.ts"] = make([]byte, 1<<20)
	delete(r.s.objects, dir(broken, 1)+"720p/seg_00001.ts")
	r.n.failAdd = func(parts []kubo.Part) bool { return strings.Contains(parts[0].Abspath, big.String()) }
	if rep := r.pass(); rep.Pinned != 1 || rep.Failed != 2 {
		t.Fatalf("report = %+v", rep)
	}
	r.wantState(big, "failed", CodeAddFailed)
	r.wantState(broken, "failed", CodeDanglingReference)
	r.wantState(small, "pinned", "")
	spent := r.l.budget["enrolment"]
	if rep := r.pass(); rep.Pinned+rep.Failed != 0 || r.l.budget["enrolment"] != spent {
		t.Fatalf("a failed tree was re-read inside its delay: %+v, budget %d -> %d", rep, spent, r.l.budget["enrolment"])
	}
	r.l.age(big, 2*time.Hour)
	r.l.age(broken, 2*time.Hour)
	if rep := r.pass(); rep.Failed != 1 || r.l.budget["enrolment"] <= spent+(1<<20) {
		t.Fatalf("after the short delay only the transient failure is retried: %+v", rep)
	}
	r.l.age(broken, 7*24*time.Hour)
	if rep := r.pass(); rep.Failed != 1 {
		t.Fatalf("after the permanent delay the refused tree is retried: %+v", rep)
	}
	r.wantState(broken, "failed", CodeDanglingReference)
}

// Small objects are read twice (copy add, then nocopy add) and the budget
// pre-check counts them twice, so the check matches what the pass spends.
func TestPassBudgetCountsSmallObjectsTwice(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	r.s.objects[dir(v, 1)+"720p/seg_00001.ts"] = make([]byte, 1<<10) // tiny
	need := int64(len(master)+len(variant)+segSize) + 2*(1<<10)
	r.l.budget["swarm"] = r.set.DailyBudgetBytes - need + 1
	if rep := r.pass(); !rep.Degraded || len(r.l.pins) != 0 {
		t.Fatalf("report = %+v; the pre-check counted the small object once", rep)
	}
	r.l.budget["swarm"] = r.set.DailyBudgetBytes - need
	if rep := r.pass(); rep.Pinned != 1 || r.l.budget["enrolment"] != need {
		t.Fatalf("report = %+v, enrolment bytes %d, want %d", rep, r.l.budget["enrolment"], need)
	}
}

// A row still enrolling at the start of a pass was interrupted (one enroller
// runs at a time). One with a root may have blocks on the node, or even a pin
// (a crash between PinAdd and MarkReferencePinPinned), so it is withdrawn for
// the sweep rather than left enrolling, where the origin would keep approving
// its objects and the candidates query would never offer it again.
func TestPassWithdrawsAnInterruptedEnrolmentWithARoot(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	root := "bafyinterrupted"
	r.l.pins[1] = &sqlcgen.IpfsReferencePin{ID: 1, VideoID: v, MasterKey: dir(v, 1) + "master.m3u8",
		State: "enrolling", RootCid: &root}
	r.l.nextID = 1
	r.pass()
	r.wantState(v, "withdrawing", CodeInterrupted)
}

// Retried failures queue behind never-attempted candidates: a large tree that
// keeps failing its add, retried every delay with the oldest clock, would
// otherwise spend the day's budget first and halt every pass before a fresh
// video is reached.
func TestPassEnrolsAFreshCandidateBeforeRetryingAFailure(t *testing.T) {
	r := newRig(t)
	big, small := uuid.New(), uuid.New()
	r.video(big)
	r.s.objects[dir(big, 1)+"720p/seg_00000.ts"] = make([]byte, 1<<20)
	r.n.failAdd = func(parts []kubo.Part) bool { return strings.Contains(parts[0].Abspath, big.String()) }
	r.pass()
	r.wantState(big, "failed", CodeAddFailed)
	r.video(small) // newer clock than big
	r.l.age(big, 2*time.Hour)
	// Room for the small tree, not for the big one.
	r.l.budget["enrolment"] = r.set.DailyBudgetBytes - (int64(len(master)+len(variant)) + 2*segSize)
	rep := r.pass()
	r.wantState(small, "pinned", "")
	if !rep.Degraded {
		t.Fatalf("the failing tree should then wait for budget: %+v", rep)
	}
	r.wantState(big, "failed", CodeAddFailed)
}

// A row the enroller withdrew for a cause of its own (here a failed pin) is a
// failure in all but name: once the sweep ends it withdrawn, it waits the
// failed-row delay instead of being re-read on the next pass.
func TestPassRetriesASelfWithdrawnRowOnlyAfterItsDelay(t *testing.T) {
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	r.n.pinErr = errors.New("pin/add: timeout")
	r.pass()
	r.n.pinErr = nil
	r.l.pins[r.l.pin(v).ID].State = "withdrawn" // as the sweep leaves it
	spent := r.l.budget["enrolment"]
	if rep := r.pass(); rep.Pinned != 0 || r.l.budget["enrolment"] != spent {
		t.Fatalf("re-read inside the retry delay: %+v", rep)
	}
	r.l.age(v, 2*time.Hour)
	if rep := r.pass(); rep.Pinned != 1 {
		t.Fatalf("not retried after the delay: %+v", rep)
	}
}
