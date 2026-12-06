package enroll

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The ledger is written only by the enroller (build plan decision 3): it is
// enforced by code path, not a database role, so no non-test file outside this
// package and the enroll subcommand may call a ledger write query. Tests seed
// fixtures and are exempt; the byte counters (AddReferenceBudgetBytes) are
// shared with the origin and are not ledger rows.
func TestOnlyTheEnrollerWritesTheLedger(t *testing.T) {
	writes := regexp.MustCompile(`\b(InsertReferencePin|InsertReferenceObject|RecordReferencePinRoot|MarkReferencePinPinned|SetReferencePinState)\(`)
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	scanned := 0
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		if d.IsDir() {
			if path != root && (d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".") ||
				rel == "internal/store/sqlcgen" || rel == "internal/ipfsreference/enroll") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || rel == "cmd/api/ipfs_reference_enroll.go" {
			return nil
		}
		scanned++
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if m := writes.Find(src); m != nil {
			t.Errorf("%s calls %s; only internal/ipfsreference/enroll writes the ledger", rel, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 100 {
		t.Fatalf("scanned only %d files; the walk did not cover the module", scanned)
	}
}
