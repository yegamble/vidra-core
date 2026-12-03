package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Local is a Backend backed by a directory on the local filesystem. It is the
// development/single-node default.
type Local struct {
	root string
}

func (l *Local) ListObjects(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	full, err := l.resolve(prefix)
	if err != nil {
		return nil, err
	}
	var objects []ObjectInfo
	err = filepath.WalkDir(full, func(p string, d os.DirEntry, werr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if werr != nil {
			if os.IsNotExist(werr) {
				return nil
			}
			return werr
		}
		if d.IsDir() || isPutTemp(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("storage: inventory contains a nonregular file")
		}
		rel, err := filepath.Rel(l.root, p)
		if err != nil {
			return err
		}
		objects = append(objects, ObjectInfo{Key: filepath.ToSlash(rel), Size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return objects, nil
}

// NewLocal creates a Local backend rooted at dir, creating it if needed.
func NewLocal(dir string) (*Local, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, err
	}
	return &Local{root: abs}, nil
}

// resolve maps an object key to a filesystem path guaranteed to stay within the
// root. Keys are relative, forward-slash paths: empty, absolute, NUL-bearing, or
// any-".."-segment keys are rejected outright by validateKey (rather than
// silently cleaned) so the contract is predictable and backend-independent. The
// final Rel check is the hard belt-and-braces guarantee that nothing escapes
// the root.
func (l *Local) resolve(key string) (string, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	full := filepath.Join(l.root, filepath.FromSlash(key))
	rel, err := filepath.Rel(l.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrInvalidKey
	}
	return full, nil
}

// Path returns the resolved local filesystem path for key, implementing
// storage.PathProvider. It applies the same traversal-safe resolution as the
// read/write methods and does not require the object to exist.
func (l *Local) Path(key string) (string, error) {
	return l.resolve(key)
}

// Put writes r to the object at key, creating parent directories.
//
// Every failure path is classified (see classify.go): a media root on a
// read-only mount or owned by another uid is EACCES/EROFS — the local shape of
// an S3 credential that can read but not write — and a full disk is ENOSPC. Both
// used to arrive at the uploader as a bare 500 with the cause in the server log
// only.
func (l *Local) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	// A caller that has already given up (request gone, job cancelled) gets
	// nothing written, and an object already at key is left alone.
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("storage: put: %w", err)
	}
	full, err := l.resolve(key)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, classifyLocal("put", err)
	}
	// Write beside the destination and rename over it. WHY: stable keys
	// (avatars, captions, playlist covers) are REPLACED while a database row
	// still points at the old object; truncating the final path first meant a
	// cancelled or failed copy destroyed it. Same directory, so the rename
	// stays on one filesystem and is atomic: readers see the old object or the
	// new one, never a partial one.
	f, tmp, err := createPutTemp(dir)
	if err != nil {
		return 0, classifyLocal("put", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp) // only the temp; an existing object is never touched
		}
	}()
	// WHY the conditional wrapper: a per-chunk ctx check hides *os.File from
	// io.Copy, which loses the kernel file-to-file copy path that file-backed
	// callers (the HLS packager) rely on. A file source is a bounded local read
	// that finishes on its own, so it is covered by the checks before and after
	// the copy; any other reader (a request body, a network stream) can block or
	// run long, so it is wrapped to stop at the next chunk.
	src := r
	if _, isFile := r.(*os.File); !isFile {
		src = ctxReader{ctx: ctx, r: r}
	}
	n, copyErr := io.Copy(f, src)
	closeErr := f.Close()
	if copyErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(copyErr, ctxErr) {
			return 0, fmt.Errorf("storage: put: %w", ctxErr) // the caller's doing, not a storage fault
		}
		return 0, classifyLocal("put", copyErr)
	}
	if closeErr != nil {
		return 0, classifyLocal("put", closeErr)
	}
	// Last chance to honour a cancellation before the old object is replaced.
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("storage: put: %w", err)
	}
	if err := os.Rename(tmp, full); err != nil {
		return 0, classifyLocal("put", err)
	}
	committed = true
	return n, nil
}

// An in-flight Put's temp file is named putTempPrefix + random + putTempSuffix
// in the destination's directory. Every enumeration of the root skips such
// names (isPutTemp): otherwise the GC sweep would count a live write as an
// orphan and a migration would copy it as an object.
//
// A process killed mid-Put leaves its temp file behind. The GC cannot see them
// because the listings skip them, so SweepPutTemps (run daily by the media-GC
// worker) removes the stale ones; by hand, they are safe to delete once no
// write is in flight (docs/operations.md).
const (
	putTempPrefix = ".vidra-put-"
	putTempSuffix = ".tmp"
)

// createPutTemp opens a fresh exclusive temp file in dir with the mode objects
// have always had (0640, subject to umask — os.CreateTemp would force 0600).
func createPutTemp(dir string) (*os.File, string, error) {
	for range 10 {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, "", err
		}
		name := filepath.Join(dir, putTempPrefix+hex.EncodeToString(b[:])+putTempSuffix)
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return f, name, err
	}
	return nil, "", fmt.Errorf("storage: could not create a unique temp file in %s", dir)
}

func isPutTemp(name string) bool {
	return strings.HasPrefix(name, putTempPrefix) && strings.HasSuffix(name, putTempSuffix)
}

// isExactPutTemp is the DELETION predicate, stricter than isPutTemp (which only
// has to hide names from listings): the name must be exactly what createPutTemp
// mints, prefix + 16 lowercase hex digits + suffix. A sweep that deletes should
// never act on a name that merely resembles one.
func isExactPutTemp(name string) bool {
	if !isPutTemp(name) {
		return false
	}
	rnd := strings.TrimSuffix(strings.TrimPrefix(name, putTempPrefix), putTempSuffix)
	if len(rnd) != 16 {
		return false
	}
	for _, r := range rnd {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// SweepPutTemps removes the temp files a process killed mid-Put left behind,
// implementing storage.PutTempSweeper. It deletes only REGULAR files whose name
// is exactly a Put temp name (isExactPutTemp) and whose modification time is
// older than olderThan; directories, symlinks and every other name are never
// touched, however old.
//
// olderThan must be positive and should be conservative (a day or more): a
// live Put refreshes its temp file's mtime with every chunk it writes, so only
// a write that has not progressed for olderThan is treated as dead. Safe to run
// concurrently from several instances and alongside live writes: a file another
// sweeper (or a finishing Put's rename) took first is simply skipped. An
// unreadable directory is skipped and reported in the joined error while the
// rest of the tree is still swept; the count is always the number removed.
func (l *Local) SweepPutTemps(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan <= 0 {
		return 0, errors.New("storage: SweepPutTemps needs a positive age; zero would delete writes in flight")
	}
	cutoff := time.Now().Add(-olderThan)
	// WalkDir does not descend into a root that is itself a symlink (a common
	// deployment shape: STORAGE_LOCAL_ROOT pointing at a mounted volume), and
	// would report an empty walk with no error: the sweep silently off. Resolve
	// the root first. Symlinks BELOW the root are still never followed.
	root, err := filepath.EvalSymlinks(l.root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, classifyLocal("sweep", err)
	}
	removed := 0
	var errs []error
	werr := filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if werr != nil {
			if os.IsNotExist(werr) {
				return nil
			}
			// One unreadable directory must not end the sweep of the rest.
			errs = append(errs, classifyLocal("sweep", werr))
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Type().IsRegular() is false for symlinks, directories and devices, so
		// only an ordinary file can match.
		if !d.Type().IsRegular() || !isExactPutTemp(d.Name()) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			if !os.IsNotExist(ierr) {
				errs = append(errs, classifyLocal("sweep", ierr))
			}
			return nil
		}
		if !info.ModTime().Before(cutoff) {
			return nil
		}
		if rerr := os.Remove(p); rerr != nil {
			if !os.IsNotExist(rerr) {
				errs = append(errs, classifyLocal("sweep", rerr))
			}
			return nil
		}
		removed++
		return nil
	})
	if werr != nil {
		errs = append(errs, werr)
	}
	// The count is returned with the error: a partial sweep still removed files.
	return removed, errors.Join(errs...)
}

// ctxReader fails the next Read once ctx is done, so a long copy stops at the
// next chunk boundary instead of running to the end of its source.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Open returns a reader for the object at key, or ErrNotFound.
func (l *Local) Open(_ context.Context, key string) (io.ReadCloser, error) {
	full, err := l.resolve(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, classifyLocal("open", err)
	}
	return f, nil
}

// Delete removes the object at key; missing objects are not an error.
func (l *Local) Delete(_ context.Context, key string) error {
	full, err := l.resolve(key)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return classifyLocal("delete", err)
	}
	return nil
}

// DeletePrefix removes the whole "directory" at key (all objects under it),
// implementing storage.PrefixDeleter. Missing prefixes are not an error. The
// same traversal-safe resolution as every other method applies, so a hostile
// prefix can never escape the root.
func (l *Local) DeletePrefix(_ context.Context, prefix string) error {
	full, err := l.resolve(prefix)
	if err != nil {
		return err
	}
	return classifyLocal("delete", os.RemoveAll(full))
}

// ListKeys returns every object key stored under prefix (recursively), as
// forward-slash keys relative to the root, implementing storage.ObjectLister. A
// missing prefix directory returns no keys (not an error). The same
// traversal-safe resolution as every other method applies.
func (l *Local) ListKeys(_ context.Context, prefix string) ([]string, error) {
	full, err := l.resolve(prefix)
	if err != nil {
		return nil, err
	}
	var keys []string
	err = filepath.WalkDir(full, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			if os.IsNotExist(werr) {
				return nil // missing prefix: no keys
			}
			return werr
		}
		if d.IsDir() || isPutTemp(d.Name()) {
			return nil
		}
		rel, rerr := filepath.Rel(l.root, p)
		if rerr != nil {
			return rerr
		}
		keys = append(keys, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// Exists reports whether an object is stored at key.
func (l *Local) Exists(ctx context.Context, key string) (bool, error) {
	_, exists, err := l.Stat(ctx, key)
	return exists, err
}

// Stat reads an object's size without opening its contents.
func (l *Local) Stat(_ context.Context, key string) (int64, bool, error) {
	full, err := l.resolve(key)
	if err != nil {
		return 0, false, err
	}
	info, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return info.Size(), true, nil
}
