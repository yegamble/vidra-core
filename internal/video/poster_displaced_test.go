package video

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// A poster replacement is three writes that share no transaction — the row
// delete, the object Put, the row insert — because the object store cannot join
// one. These tests pin what the invalidation is told at each place that sequence
// can be interrupted or interleaved: the version it names must be the one the
// delete actually removed, and a row that was removed must be reported even when
// the write that was meant to follow it never lands.

func posterVersion(body string) string {
	sum := sha256.Sum256([]byte(body))
	return mediaroute.ThumbnailVersion(hex.EncodeToString(sum[:]))
}

// racingPosterRepo lands a whole concurrent replacement in the gap between this
// call's read of the poster row (if it makes one) and its delete: the reader is
// answered with the row as it was, and by the time the delete runs the row holds
// someone else's bytes.
type racingPosterRepo struct {
	*fakeRepo
	interloper string // sha256 the concurrent replacement stored
	landed     bool
}

func (r *racingPosterRepo) land(videoID uuid.UUID) {
	if r.landed {
		return
	}
	r.landed = true
	_ = r.fakeRepo.DeleteVideoFilesByVideoAndKind(context.Background(),
		sqlcgen.DeleteVideoFilesByVideoAndKindParams{VideoID: videoID, Kind: "thumbnail"})
	r.files[videoID] = append(r.files[videoID], sqlcgen.VideoFile{
		ID: uuid.New(), VideoID: videoID, Kind: "thumbnail", StorageKey: thumbnailKey(videoID),
		Sha256: r.interloper, CreatedAt: time.Now(),
	})
}

func (r *racingPosterRepo) GetVideoFileByKind(ctx context.Context, a sqlcgen.GetVideoFileByKindParams) (sqlcgen.VideoFile, error) {
	f, err := r.fakeRepo.GetVideoFileByKind(ctx, a)
	if a.Kind == "thumbnail" {
		r.land(a.VideoID)
	}
	return f, err
}

func (r *racingPosterRepo) DeleteVideoFilesByVideoAndKindReturningSHA256(ctx context.Context, a sqlcgen.DeleteVideoFilesByVideoAndKindReturningSHA256Params) ([]string, error) {
	if a.Kind == "thumbnail" {
		r.land(a.VideoID)
	}
	return r.fakeRepo.DeleteVideoFilesByVideoAndKindReturningSHA256(ctx, a)
}

// putFailingBackend refuses writes on demand, leaving reads alone.
type putFailingBackend struct {
	storage.Backend
	fail bool
}

func (b *putFailingBackend) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	if b.fail {
		return 0, errors.New("object store unavailable")
	}
	return b.Backend.Put(ctx, key, r)
}

// captureWarnings swaps the default logger (the one this package logs through)
// for a buffer, for the length of one test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// posterFixture is a public, published video holding the auto-generated poster
// ("frame"), with a hook log attached and a backend that can be made to fail.
func posterFixture(t *testing.T, repo Repository, owner uuid.UUID) (*Service, *replacementLog, *putFailingBackend, uuid.UUID) {
	t.Helper()
	blobs := &putFailingBackend{Backend: memBackend(t)}
	log := &replacementLog{}
	svc := NewService(repo, blobs,
		WithThumbnailer(fakeThumbnailer{jpg: []byte("frame")}),
		WithProber(fakeProber{md: media.Metadata{DurationSeconds: 10}}),
		WithMediaReplacedHook(log.hook))
	id, _ := processedVideo(t, svc, owner, 10)
	if got := svc.ThumbnailVersion(context.Background(), id); got != posterVersion("frame") {
		t.Fatalf("fixture poster version = %q, want that of the generated frame", got)
	}
	return svc, log, blobs, id
}

// Two replacements that both read the row before either deletes it both report
// the same displaced version, and the one written in between is erased without
// anyone naming it — its versioned URL then outlives it at the edge. The version
// has to be the delete's own answer.
func TestPosterReplacementNamesTheVersionItsDeleteRemoved(t *testing.T) {
	owner := uuid.New()
	interloper := strings.Repeat("ab", 32)
	repo := &racingPosterRepo{fakeRepo: newFakeRepo(owner), interloper: interloper}
	repo.landed = true // dormant while the fixture is built
	svc, log, _, id := posterFixture(t, repo, owner)
	repo.landed = false

	if _, err := svc.SetThumbnail(context.Background(), owner, id, UploadInput{
		Filename: "poster.jpg", Reader: strings.NewReader("mine"),
	}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}
	if !repo.landed {
		t.Fatal("the concurrent replacement never landed; the test proved nothing")
	}
	if want := []string{mediaroute.ThumbnailVersion(interloper)}; len(log.replaced) != 1 || log.replaced[0] != want[0] {
		t.Fatalf("hook reported displaced versions %v, want %v — the row this call deleted", log.replaced, want)
	}
}

// The delete commits on its own. If the Put that follows it fails, the row is
// gone and the origin answers 404, but a shared cache is still serving the old
// poster — so the failure return has to invalidate it too.
func TestFailedPosterWriteStillPurgesTheRowItDisplaced(t *testing.T) {
	for name, replace := range map[string]func(*Service, uuid.UUID, uuid.UUID) error{
		"upload": func(svc *Service, owner, id uuid.UUID) error {
			_, err := svc.SetThumbnail(context.Background(), owner, id, UploadInput{Filename: "poster.jpg", Reader: strings.NewReader("new")})
			return err
		},
		"frame": func(svc *Service, owner, id uuid.UUID) error {
			_, err := svc.SetThumbnailFromFrame(context.Background(), owner, id, 1)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			owner := uuid.New()
			svc, log, blobs, id := posterFixture(t, newFakeRepo(owner), owner)
			blobs.fail = true

			if err := replace(svc, owner, id); err == nil {
				t.Fatal("replacement succeeded against a failing object store")
			}
			if len(log.replaced) != 1 || log.replaced[0] != posterVersion("frame") {
				t.Fatalf("hook reported %v, want exactly the displaced poster's version %q", log.replaced, posterVersion("frame"))
			}
		})
	}
}

// With no previous poster a failed write displaced nothing: the edge holds
// nothing this call made wrong, and a purge would be spent on a URL that was
// never cached.
func TestFailedFirstPosterWritePurgesNothing(t *testing.T) {
	owner := uuid.New()
	blobs := &putFailingBackend{Backend: memBackend(t)}
	log := &replacementLog{}
	svc := NewService(newFakeRepo(owner), blobs, WithMediaReplacedHook(log.hook))
	ctx := context.Background()
	v, _ := svc.CreateDraft(ctx, uuid.New(), CreateInput{Title: "t", Privacy: "public"})
	if _, err := svc.Process(ctx, v.ID, "web-videos/x.mp4"); err != nil {
		t.Fatalf("Process: %v", err)
	}
	blobs.fail = true

	if _, err := svc.SetThumbnail(ctx, owner, v.ID, UploadInput{Filename: "poster.jpg", Reader: strings.NewReader("new")}); err == nil {
		t.Fatal("SetThumbnail succeeded against a failing object store")
	}
	if got := log.snapshot(); len(got) != 0 {
		t.Fatalf("hook fired %v with nothing displaced, want nothing", got)
	}

	// The successful first poster still announces itself, with no version to name.
	blobs.fail = false
	if _, err := svc.SetThumbnail(ctx, owner, v.ID, UploadInput{Filename: "poster.jpg", Reader: strings.NewReader("new")}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}
	if len(log.replaced) != 1 || log.replaced[0] != "" {
		t.Fatalf("hook reported %v for a first poster, want one unversioned replacement", log.replaced)
	}
}

// A delete that errors has an unknown outcome — the statement may have been
// applied before the connection dropped. That must not read as "no poster was
// displaced": it is logged, and the bare URL (the one that needs no version to
// name) is invalidated regardless.
func TestPosterDeleteErrorIsLoggedAndStillPurgesTheBareURL(t *testing.T) {
	owner := uuid.New()
	repo := newFakeRepo(owner)
	svc, log, _, id := posterFixture(t, repo, owner)
	warnings := captureWarnings(t)
	boom := errors.New("connection reset")
	repo.deleteReturningErr = boom

	_, err := svc.SetThumbnail(context.Background(), owner, id, UploadInput{Filename: "poster.jpg", Reader: strings.NewReader("new")})
	if !errors.Is(err, boom) {
		t.Fatalf("SetThumbnail error = %v, want the delete's own error", err)
	}
	if len(log.replaced) != 1 || log.replaced[0] != "" {
		t.Fatalf("hook reported %v, want one unversioned (bare URL) invalidation", log.replaced)
	}
	if out := warnings.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, id.String()) {
		t.Fatalf("delete failure was not logged at warn with the video id; log:\n%s", out)
	}
}

// ThumbnailVersion answers "" both for "no poster" and for "could not find
// out". Only the second is worth an operator's attention, and only it is logged.
func TestThumbnailVersionLogsALookupFailureButNotAMiss(t *testing.T) {
	owner := uuid.New()
	repo := newFakeRepo(owner)
	svc := NewService(repo, memBackend(t))
	warnings := captureWarnings(t)
	id := uuid.New()

	if got := svc.ThumbnailVersion(context.Background(), id); got != "" || warnings.Len() != 0 {
		t.Fatalf("a missing poster gave version %q and logged %q, want neither", got, warnings.String())
	}
	repo.fileByKindErr = errors.New("connection reset")
	if got := svc.ThumbnailVersion(context.Background(), id); got != "" {
		t.Fatalf("version = %q on a failed lookup, want none", got)
	}
	if !strings.Contains(warnings.String(), "level=WARN") {
		t.Fatalf("a failed lookup was not logged; log:\n%s", warnings.String())
	}
}

// Concurrent poster replacements can leave two thumbnail rows, and an edge may
// hold either one's ?v= URL, so the set names every row's version — not just the
// newest, which is all ThumbnailVersion can answer.
func TestThumbnailVersionsNamesEveryPosterRow(t *testing.T) {
	repo := newFakeRepo(uuid.New())
	svc := NewService(repo, memBackend(t))
	id := uuid.New()
	now := time.Now()
	add := func(kind, body string, age time.Duration) {
		repo.files[id] = append(repo.files[id], sqlcgen.VideoFile{
			ID: uuid.New(), VideoID: id, Kind: kind, StorageKey: kind + "/" + body,
			Sha256: fullDigest(body), CreatedAt: now.Add(-age),
		})
	}
	add("thumbnail", "old", time.Minute)
	add("original", "src", time.Minute)
	add("thumbnail", "new", 0)

	got := versionsOf(t, svc, id)
	want := []string{mediaroute.ThumbnailVersion(fullDigest("old")), mediaroute.ThumbnailVersion(fullDigest("new"))}
	if !slices.Equal(got, want) {
		t.Fatalf("versions = %v, want %v (every thumbnail row, no other kind)", got, want)
	}
}

func fullDigest(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// lateInterloperRepo lands another replacement's poster row AFTER this call's
// delete and BEFORE its insert — the interleaving the delete alone cannot see.
type lateInterloperRepo struct {
	*fakeRepo
	interloper string
	landed     bool
}

func (r *lateInterloperRepo) CreateVideoFile(ctx context.Context, a sqlcgen.CreateVideoFileParams) (sqlcgen.VideoFile, error) {
	if a.Kind == "thumbnail" && !r.landed && r.interloper != "" {
		r.landed = true
		r.files[a.VideoID] = append(r.files[a.VideoID], sqlcgen.VideoFile{
			ID: uuid.New(), VideoID: a.VideoID, Kind: "thumbnail", StorageKey: thumbnailKey(a.VideoID),
			Sha256: r.interloper, CreatedAt: time.Now().Add(-time.Second),
		})
	}
	return r.fakeRepo.CreateVideoFile(ctx, a)
}

// A row inserted between this replacement's delete and its insert was never
// read by anything. The replacement converges: once its own row is in, every
// other poster row is removed and its version reported through the hook, so no
// ?v= URL is left that nothing ever purged.
func TestPosterReplacementConvergesOnItsOwnRow(t *testing.T) {
	owner := uuid.New()
	interloper := fullDigest("interloper")
	repo := &lateInterloperRepo{fakeRepo: newFakeRepo(owner)}
	svc, log, _, id := posterFixture(t, repo, owner)
	repo.interloper = interloper

	if _, err := svc.SetThumbnail(context.Background(), owner, id, UploadInput{
		Filename: "poster.jpg", Reader: strings.NewReader("mine"),
	}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}
	if !repo.landed {
		t.Fatal("the interleaved row never landed; the test proved nothing")
	}
	if got, want := versionsOf(t, svc, id), []string{mediaroute.ThumbnailVersion(fullDigest("mine"))}; !slices.Equal(got, want) {
		t.Fatalf("poster versions left = %v, want only this replacement's %v", got, want)
	}
	if want := mediaroute.ThumbnailVersion(interloper); !slices.Contains(log.replaced, want) {
		t.Fatalf("hook reported %v, want the interleaved row's version %s among them", log.replaced, want)
	}
}

// newerInterloperRepo lands a NEWER poster row after this call's insert and
// before its delete-others: the other replacement is the winner. Deleting "every
// row but mine" would erase the winner's row, and with two replacements each
// doing that to the other the video would be left with no poster row at all.
type newerInterloperRepo struct {
	*fakeRepo
	interloper string
	landed     bool
}

func (r *newerInterloperRepo) DeleteOtherVideoFilesByKindReturningSHA256(ctx context.Context, a sqlcgen.DeleteOtherVideoFilesByKindReturningSHA256Params) ([]string, error) {
	if a.Kind == "thumbnail" && !r.landed && r.interloper != "" {
		r.landed = true
		r.files[a.VideoID] = append(r.files[a.VideoID], sqlcgen.VideoFile{
			ID: uuid.New(), VideoID: a.VideoID, Kind: "thumbnail", StorageKey: thumbnailKey(a.VideoID),
			Sha256: r.interloper, CreatedAt: time.Now().Add(time.Hour),
		})
	}
	return r.fakeRepo.DeleteOtherVideoFilesByKindReturningSHA256(ctx, a)
}

// The newest row is never deleted by anyone: a replacement removes only rows
// OLDER than its own.
func TestPosterConvergenceNeverDeletesANewerRow(t *testing.T) {
	owner := uuid.New()
	interloper := fullDigest("winner")
	repo := &newerInterloperRepo{fakeRepo: newFakeRepo(owner)}
	svc, _, _, id := posterFixture(t, repo, owner)
	repo.interloper = interloper

	if _, err := svc.SetThumbnail(context.Background(), owner, id, UploadInput{
		Filename: "poster.jpg", Reader: strings.NewReader("mine"),
	}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}
	if !repo.landed {
		t.Fatal("the newer row never landed; the test proved nothing")
	}
	if got := versionsOf(t, svc, id); !slices.Contains(got, mediaroute.ThumbnailVersion(interloper)) {
		t.Fatalf("poster versions left = %v: the newer row was deleted", got)
	}
}

// Both replacements insert before either deletes: whichever delete-others runs
// first, and in either order, one row (the newest) is left and never zero.
func TestDeleteOthersNeverEmptiesThePoster(t *testing.T) {
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		repo := newFakeRepo(uuid.New())
		id := uuid.New()
		now := time.Now()
		rows := []sqlcgen.VideoFile{
			{ID: uuid.New(), VideoID: id, Kind: "thumbnail", Sha256: fullDigest("a"), CreatedAt: now},
			{ID: uuid.New(), VideoID: id, Kind: "thumbnail", Sha256: fullDigest("b"), CreatedAt: now.Add(time.Millisecond)},
		}
		repo.files[id] = slices.Clone(rows)
		for _, i := range order {
			if _, err := repo.DeleteOtherVideoFilesByKindReturningSHA256(context.Background(),
				sqlcgen.DeleteOtherVideoFilesByKindReturningSHA256Params{
					VideoID: id, Kind: "thumbnail", CreatedAt: rows[i].CreatedAt, FileID: rows[i].ID,
				}); err != nil {
				t.Fatal(err)
			}
			if len(repo.files[id]) == 0 {
				t.Fatalf("order %v: no poster row left after replacement %d's cleanup", order, i)
			}
		}
		if got := repo.files[id]; len(got) != 1 || got[0].ID != rows[1].ID {
			t.Fatalf("order %v: rows left = %v, want only the newest", order, got)
		}
	}
}

func versionsOf(t *testing.T, svc *Service, id uuid.UUID) []string {
	t.Helper()
	got, err := svc.ThumbnailVersions(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
