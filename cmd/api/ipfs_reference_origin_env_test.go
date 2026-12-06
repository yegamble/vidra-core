package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// forbiddenEnvReads are the calls that would let the origin read configuration
// outside its narrow loader: the full config loaders and every process
// environment read.
var forbiddenEnvReads = map[string]map[string]bool{
	"os": {"Getenv": true, "LookupEnv": true, "Environ": true},
	"github.com/vidra/vidra-core/internal/config": {"Load": true, "LoadFrom": true},
}

// originEnvReads returns every forbidden reference in src, except os.LookupEnv
// passed straight to handoff (runIPFSReferenceOriginWith, or the enroller's
// runIPFSReferenceEnrollWith), the one hand-off to the narrow loader. Import aliases are resolved, and a reference that is not called (a
// function value) counts too.
func originEnvReads(t *testing.T, src string, handoff ...string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "origin.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	local := map[string]string{} // local package name -> import path
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		local[name] = path
	}
	if len(handoff) == 0 {
		handoff = []string{"runIPFSReferenceOriginWith"}
	}
	allowed := map[*ast.SelectorExpr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == handoff[0] {
				for _, arg := range call.Args {
					if sel, ok := arg.(*ast.SelectorExpr); ok {
						if x, ok := sel.X.(*ast.Ident); ok && local[x.Name] == "os" && sel.Sel.Name == "LookupEnv" {
							allowed[sel] = true
						}
					}
				}
			}
		}
		return true
	})
	var found []string
	handoffs := 0
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		x, ok := sel.X.(*ast.Ident)
		if !ok || !forbiddenEnvReads[local[x.Name]][sel.Sel.Name] {
			return true
		}
		if allowed[sel] && handoffs == 0 {
			handoffs++
			return true
		}
		found = append(found, local[x.Name]+"."+sel.Sel.Name)
		return true
	})
	return found
}

const originSource = "ipfs_reference_origin.go"

// The origin's configuration reaches it only through the narrow loader. The
// integration test sees reads through the injected lookup only, so this static
// check is what refuses a config.Load or an os.Getenv added to the subcommand.
func TestIPFSReferenceOriginReadsNoEnvironmentDirectly(t *testing.T) {
	b, err := os.ReadFile(originSource)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if got := originEnvReads(t, src); len(got) != 0 {
		t.Fatalf("%s reads configuration outside config.LoadIPFSReferenceOrigin: %v", originSource, got)
	}
	// The guard itself: each forbidden addition to the real file is caught.
	for _, add := range []string{
		`var _ = os.Getenv("JWT_SECRET")`,
		`var _, _ = os.LookupEnv("REDIS_URL")`,
		`var _ = os.Environ()`,
		`var _, _ = config.Load()`,
		`var _, _ = config.LoadFrom(os.LookupEnv)`,
		`var _ = runIPFSReferenceOriginWith(nil, os.LookupEnv)`, // a second hand-off
		`var lookup = os.LookupEnv`,
	} {
		if got := originEnvReads(t, src+"\n"+add+"\n"); len(got) == 0 {
			t.Errorf("guard missed: %s", add)
		}
	}
}
