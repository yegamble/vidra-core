package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

// The enroller holds the node's add-capable token, so its configuration must
// reach it only through config.LoadIPFSReferenceEnroll.
func TestIPFSReferenceEnrollReadsNoEnvironmentDirectly(t *testing.T) {
	b, err := os.ReadFile("ipfs_reference_enroll.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if got := originEnvReads(t, src, "runIPFSReferenceEnrollWith"); len(got) != 0 {
		t.Fatalf("ipfs_reference_enroll.go reads configuration outside config.LoadIPFSReferenceEnroll: %v", got)
	}
	if got := originEnvReads(t, src+"\nvar _ = os.Getenv(\"JWT_SECRET\")\n", "runIPFSReferenceEnrollWith"); len(got) == 0 {
		t.Error("guard missed an os.Getenv")
	}
}

// A retry delay under the pass's floor is refused at start, before any
// connection: the pass would refuse every run instead.
func TestRunIPFSReferenceEnrollRefusesRetryBelowTheFloor(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL": "postgres://enroll@127.0.0.1:1/none", "STORAGE_LOCAL_ROOT": t.TempDir(),
		"IPFS_REFERENCE_RPC_URL": "http://127.0.0.1:1", "IPFS_REFERENCE_RPC_TOKEN_FILE": "/run/secrets/rpc",
		"IPFS_REFERENCE_ENROLL_RETRY_FAILED_AFTER": "30m",
	}
	err := runIPFSReferenceEnrollWith(context.Background(), func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err == nil || !strings.Contains(err.Error(), "floor") {
		t.Fatalf("err = %v, want the retry floor refusal", err)
	}
}
