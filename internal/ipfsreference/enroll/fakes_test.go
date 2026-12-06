package enroll

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/ipfsreference/kubo"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// fakeLedger mirrors the SQL of internal/store/queries/ipfs_reference.sql:
// InsertReferencePin's re-arm, SetReferencePinState's legal transitions, the
// candidates anti-join with its failed-row retry delay. `offer` stands in for
// the eligibility view plus the hold-back gate. epoch is the stored fencing
// token (0206): a write carrying another one changes nothing.
type fakeLedger struct {
	mu        sync.Mutex
	epoch     int64
	nextID    int64
	pins      map[int64]*sqlcgen.IpfsReferencePin
	objects   map[string]sqlcgen.InsertReferenceObjectParams
	budget    map[string]int64
	offer     []sqlcgen.ListReferenceEnrolmentCandidatesRow
	playlists map[uuid.UUID]sqlcgen.StreamingPlaylist
	view      map[uuid.UUID]string
	since     map[uuid.UUID]time.Time // video_public_since
	reports   map[uuid.UUID]bool      // an open report names the video
	// rootLookups counts ListHeldReferencePinsByRoot calls per root.
	rootLookups map[string]int
}

// gate mirrors ReferenceEnrolmentGate and the candidates WHERE clause.
func (f *fakeLedger) gate(video uuid.UUID, master string, holdbackDays int64) bool {
	since, ok := f.since[video]
	return f.view[video] == master && !f.reports[video] && ok &&
		!since.After(time.Now().AddDate(0, 0, -int(holdbackDays)))
}

func newFakeLedger() *fakeLedger {
	return &fakeLedger{pins: map[int64]*sqlcgen.IpfsReferencePin{}, objects: map[string]sqlcgen.InsertReferenceObjectParams{},
		budget: map[string]int64{}, playlists: map[uuid.UUID]sqlcgen.StreamingPlaylist{}, view: map[uuid.UUID]string{},
		since: map[uuid.UUID]time.Time{}, reports: map[uuid.UUID]bool{}}
}

func (f *fakeLedger) find(video uuid.UUID, master string) *sqlcgen.IpfsReferencePin {
	for _, p := range f.pins {
		if p.VideoID == video && p.MasterKey == master {
			return p
		}
	}
	return nil
}

func (f *fakeLedger) ListReferenceEnrolmentCandidates(_ context.Context, a sqlcgen.ListReferenceEnrolmentCandidatesParams) ([]sqlcgen.ListReferenceEnrolmentCandidatesRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Never-attempted (and withdrawn) candidates come before retried failed
	// rows, as the query's ORDER BY puts them.
	var out, retried []sqlcgen.ListReferenceEnrolmentCandidatesRow
	for _, c := range f.offer {
		p := f.find(c.VideoID, c.MasterKey)
		delay := a.RetryFailedAfterSeconds
		if p != nil && slices.Contains(a.PermanentCodes, p.LastErrorCode) {
			delay = a.RetryPermanentAfterSeconds
		}
		self := p != nil && p.State == "withdrawn" && slices.Contains(a.SelfWithdrawnCodes, p.LastErrorCode)
		retry := p != nil && (p.State == "failed" || self) &&
			!p.UpdatedAt.After(time.Now().Add(-time.Duration(delay)*time.Second))
		switch {
		case !f.gate(c.VideoID, c.MasterKey, a.HoldbackDays):
		case p == nil || p.State == "withdrawn" && !self:
			out = append(out, c)
		case retry:
			retried = append(retried, c)
		}
	}
	out = append(out, retried...)
	return out[:min(len(out), int(a.Lim))], nil
}

func (f *fakeLedger) ListReferencePinsByState(_ context.Context, a sqlcgen.ListReferencePinsByStateParams) ([]sqlcgen.IpfsReferencePin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlcgen.IpfsReferencePin
	for _, p := range f.pins {
		if p.State == a.State {
			out = append(out, *p)
		}
	}
	sort.Slice(out, func(i, j int) bool { // ORDER BY updated_at, id
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.Before(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (f *fakeLedger) InsertReferencePin(_ context.Context, a sqlcgen.InsertReferencePinParams) (sqlcgen.InsertReferencePinRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.find(a.VideoID, a.MasterKey)
	switch {
	case a.Epoch != f.epoch:
		return sqlcgen.InsertReferencePinRow{}, pgx.ErrNoRows
	case p == nil:
		f.nextID++
		p = &sqlcgen.IpfsReferencePin{ID: f.nextID, VideoID: a.VideoID, MasterKey: a.MasterKey}
		f.pins[p.ID] = p
	case p.State == "withdrawn" || (p.State == "failed" && p.RootCid == nil):
		for oid, o := range f.objects {
			if o.PinID == p.ID {
				delete(f.objects, oid)
			}
		}
	default:
		return sqlcgen.InsertReferencePinRow{}, pgx.ErrNoRows
	}
	p.State, p.RootCid, p.LastErrorCode, p.UpdatedAt = "enrolling", nil, "", time.Now()
	p.Chunker, p.ChunkSize, p.CidVersion, p.RawLeaves, p.WrapWithDirectory = a.Chunker, a.ChunkSize, a.CidVersion, a.RawLeaves, a.WrapWithDirectory
	return sqlcgen.InsertReferencePinRow{ID: p.ID, VideoID: p.VideoID, MasterKey: p.MasterKey, State: p.State}, nil
}

func (f *fakeLedger) InsertReferenceObject(_ context.Context, a sqlcgen.InsertReferenceObjectParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a.Sha256 != nil && *a.Sha256 == "" {
		return 0, errors.New("fake: CHECK (sha256 ~ '^[0-9a-f]{64}$') violated by an empty hash")
	}
	if o, ok := f.objects[a.Oid]; a.Epoch != f.epoch || ok && o.PinID != a.PinID {
		return 0, nil
	}
	f.objects[a.Oid] = a
	return 1, nil
}

func (f *fakeLedger) RecordReferencePinRoot(_ context.Context, a sqlcgen.RecordReferencePinRootParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pins[a.ID]; a.Epoch == f.epoch && p != nil && p.State == "enrolling" && p.RootCid == nil {
		root := a.RootCid
		p.RootCid = &root
		return 1, nil
	}
	return 0, nil
}

func (f *fakeLedger) MarkReferencePinPinned(_ context.Context, a sqlcgen.MarkReferencePinPinnedParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pins[a.ID]; a.Epoch == f.epoch && p != nil && p.State == "enrolling" && p.RootCid != nil && *p.RootCid == a.RootCid {
		p.State, p.Bytes, p.Objects, p.LastErrorCode = "pinned", a.Bytes, a.Objects, ""
		return 1, nil
	}
	return 0, nil
}

func (f *fakeLedger) SetReferencePinState(_ context.Context, a sqlcgen.SetReferencePinStateParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pins[a.ID]
	if a.Epoch != f.epoch || p == nil || p.State != a.FromState {
		return 0, nil
	}
	hasRoot := p.RootCid != nil
	legal := (p.State == "enrolling" && !hasRoot && a.ToState == "failed") ||
		(p.State == "enrolling" && hasRoot && a.ToState == "withdrawing") ||
		((p.State == "pinned" || p.State == "withdrawing") && a.ToState == "withdrawing") ||
		(p.State == "withdrawing" && a.ToState == "withdrawn")
	if !legal {
		return 0, nil
	}
	p.State, p.LastErrorCode, p.UpdatedAt = a.ToState, a.ErrorCode, time.Now()
	return 1, nil
}

func (f *fakeLedger) ReferenceBudgetToday(context.Context) ([]sqlcgen.ReferenceBudgetTodayRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlcgen.ReferenceBudgetTodayRow
	for c, b := range f.budget {
		out = append(out, sqlcgen.ReferenceBudgetTodayRow{Consumer: c, Bytes: b})
	}
	return out, nil
}

func (f *fakeLedger) AddReferenceBudgetBytes(_ context.Context, a sqlcgen.AddReferenceBudgetBytesParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.budget[a.Consumer] += a.Bytes
	return f.budget[a.Consumer], nil
}

func (f *fakeLedger) ReferenceEnrollEpochHeld(_ context.Context, epoch int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return epoch == f.epoch, nil
}

func (f *fakeLedger) GetStreamingPlaylist(_ context.Context, video uuid.UUID) (sqlcgen.StreamingPlaylist, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sp, ok := f.playlists[video]
	if !ok {
		return sp, pgx.ErrNoRows
	}
	return sp, nil
}

func (f *fakeLedger) PublicReferenceMasterKey(_ context.Context, video uuid.UUID) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.view[video]
	if !ok {
		return "", pgx.ErrNoRows
	}
	return m, nil
}

func (f *fakeLedger) ReferenceEnrolmentGate(_ context.Context, a sqlcgen.ReferenceEnrolmentGateParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gate(a.VideoID, a.MasterKey, a.HoldbackDays), nil
}

// age backdates a row's updated_at, as time passing would.
func (f *fakeLedger) age(video uuid.UUID, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pins {
		if p.VideoID == video {
			p.UpdatedAt = p.UpdatedAt.Add(-d)
		}
	}
}

func (f *fakeLedger) ReferenceMasterKeyLiveElsewhere(_ context.Context, a sqlcgen.ReferenceMasterKeyLiveElsewhereParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pins {
		if p.MasterKey == a.MasterKey && p.VideoID != a.VideoID &&
			(p.State == "enrolling" || p.State == "pinned" || p.State == "withdrawing") {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeLedger) pin(video uuid.UUID) sqlcgen.IpfsReferencePin {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pins {
		if p.VideoID == video {
			return *p
		}
	}
	return sqlcgen.IpfsReferencePin{}
}

// fakeStorage lists recursively by prefix, like storage.ObjectLister, and
// records every prefix listed and every key opened.
type fakeStorage struct {
	mu      sync.Mutex
	objects map[string][]byte
	listed  []string
	opened  map[string]int
	onOpen  func(key string)
	listErr error
}

func (s *fakeStorage) ListObjects(_ context.Context, prefix string) ([]storage.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listed = append(s.listed, prefix)
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []storage.ObjectInfo
	for k, b := range s.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, storage.ObjectInfo{Key: k, Size: int64(len(b))})
		}
	}
	return out, nil
}

func (s *fakeStorage) Open(_ context.Context, key string) (io.ReadCloser, error) {
	s.mu.Lock()
	b, ok := s.objects[key]
	if s.opened == nil {
		s.opened = map[string]int{}
	}
	s.opened[key]++
	hook := s.onOpen
	s.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// fakeNode drains every part it is given, as the real client streams them,
// and records what it received.
type fakeNode struct {
	copies, adds [][]string
	got          map[string][]byte // name -> bytes of the last nocopy add
	pinned       []string
	addErr       error
	failAdd      func(parts []kubo.Part) bool
	pinErr       error
	onAdd        func()
}

func drain(ctx context.Context, parts []kubo.Part) (map[string][]byte, []string, error) {
	got, names := map[string][]byte{}, []string{}
	for _, p := range parts {
		rc, err := p.Open(ctx)
		if err != nil {
			return nil, nil, err
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return nil, nil, err
		}
		got[p.Name], names = b, append(names, p.Name)
	}
	return got, names, nil
}

func (n *fakeNode) AddCopy(ctx context.Context, parts []kubo.Part) (string, error) {
	_, names, err := drain(ctx, parts)
	n.copies = append(n.copies, names)
	return "bafycopy", err
}

func (n *fakeNode) Add(ctx context.Context, parts []kubo.Part) (string, error) {
	got, names, err := drain(ctx, parts)
	n.adds = append(n.adds, names)
	if err != nil {
		return "", err
	}
	if n.onAdd != nil {
		n.onAdd()
	}
	n.got = got
	if n.addErr != nil {
		return "", n.addErr
	}
	if n.failAdd != nil && n.failAdd(parts) {
		return "", errors.New("kubo: add did not complete the tree")
	}
	return "bafyroot", nil
}

func (n *fakeNode) PinAdd(_ context.Context, root string) error {
	if n.pinErr != nil {
		return n.pinErr
	}
	n.pinned = append(n.pinned, root)
	return nil
}
