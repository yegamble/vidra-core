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
// node (spec §0.3). Core is one binary whose role is chosen at run time, so a
// direct-import check alone is not enough: an api package importing the
// enroller, or the enroller re-exporting this client, would put the
// add-capable client in the api's code path. The fence is therefore two-level
// and, between them, transitive:
//
//  1. only internal/ipfsreference/enroll may import this package;
//  2. only the enroller subcommand's entry-point FILE may import enroll (or any
//     package under it). That file does not exist yet, so today nothing may.
//
// What this proves: no Go file in the module, tests included, imports this
// client or the enroller except through that one entry-point file. What it does
// not prove: an import fence cannot see a call from another file of the same
// package (cmd/api is package main), that the token file stays out of the api
// and worker containers, or that the api process is never started with the
// enroll subcommand. The last two are the Compose profile's job (M3b), not the
// import graph's.
const (
	kuboImportPath   = "github.com/vidra/vidra-core/internal/ipfsreference/kubo"
	enrollImportPath = "github.com/vidra/vidra-core/internal/ipfsreference/enroll"
	// enrollEntryPoint is the only file that may import enroll: the
	// `ipfs-reference-enroll` subcommand (build plan C7c). It is not written yet.
	enrollEntryPoint = "cmd/api/ipfs_reference_enroll.go"
)

func TestOnlyTheEnrollerImportsTheReferenceClient(t *testing.T) {
	for file, imp := range importsOf(t, kuboImportPath) {
		if dir := filepath.ToSlash(filepath.Dir(file)); dir != "internal/ipfsreference/kubo" && dir != "internal/ipfsreference/enroll" {
			t.Errorf("%s imports %s; only internal/ipfsreference/enroll may", file, imp)
		}
	}
}

func TestOnlyTheEnrollSubcommandImportsTheEnroller(t *testing.T) {
	for file, imp := range importsOf(t, enrollImportPath) {
		dir := filepath.ToSlash(filepath.Dir(file))
		within := dir == "internal/ipfsreference/enroll" || strings.HasPrefix(dir, "internal/ipfsreference/enroll/")
		if !within && filepath.ToSlash(file) != enrollEntryPoint {
			t.Errorf("%s imports %s; only %s may", file, imp, enrollEntryPoint)
		}
	}
}

// importsOf returns every module file (relative to the module root, tests
// included) that imports target or a package under it.
func importsOf(t *testing.T, target string) map[string]string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	found, scanned := map[string]string{}, 0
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
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == target || strings.HasPrefix(p, target+"/") {
				rel, _ := filepath.Rel(root, path)
				found[rel] = p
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
	return found
}
