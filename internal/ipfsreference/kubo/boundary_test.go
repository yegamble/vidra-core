package kubo

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The api and the worker never hold a credential that can add to the reference
// node (spec §0.3). This client is that credential's only holder, so only the
// enroller may import it. Test files are scanned too: a test helper in another
// package would be the first step towards wiring the client there.
func TestOnlyTheEnrollerImportsTheReferenceClient(t *testing.T) {
	const self = "github.com/vidra/vidra-core/internal/ipfsreference/kubo"
	allowed := map[string]bool{
		filepath.Join("internal", "ipfsreference", "kubo"):   true,
		filepath.Join("internal", "ipfsreference", "enroll"): true,
	}
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	scanned := 0
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		scanned++
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == self && !allowed[rel] {
				t.Errorf("%s imports the reference node's add-capable client; only internal/ipfsreference/enroll may", path)
			}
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
