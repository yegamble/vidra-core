package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadIPFSReferenceEnrollReadsOnlyItsKeys(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL": "postgres://enroll@db.example.com/vidra", "STORAGE_LOCAL_ROOT": "/data/media",
		"IPFS_REFERENCE_RPC_URL": "http://172.30.82.2:5001", "IPFS_REFERENCE_RPC_TOKEN_FILE": "/run/secrets/rpc",
		"IPFS_REFERENCE_ENROLL_INTERVAL": "2m",
	}
	lookup, asked := recordingLookup(env)
	c, err := LoadIPFSReferenceEnroll(lookup)
	if err != nil {
		t.Fatalf("only the enroller's variables set: %v", err)
	}
	if c.RPCURL != "http://172.30.82.2:5001" || c.RPCTokenFile != "/run/secrets/rpc" || c.Interval != 2*time.Minute ||
		c.RetryFailedAfter != 6*time.Hour || c.RetryPermanentAfter != 7*24*time.Hour || c.PassTimeout != time.Hour || c.StorageLocalRoot != "/data/media" {
		t.Fatalf("config = %+v", c)
	}
	// A literal, not IPFSReferenceEnrollKeys: adding a secret to the loader and
	// to that list together must still fail here, in review.
	allowed := []string{
		"DATABASE_URL", "LOG_LEVEL", "LOG_FORMAT", "STORAGE_BACKEND", "STORAGE_LOCAL_ROOT",
		"STORAGE_S3_ENDPOINT", "STORAGE_S3_READ_ENDPOINT", "STORAGE_S3_BUCKET", "STORAGE_S3_ACCESS_KEY",
		"STORAGE_S3_SECRET_KEY", "STORAGE_S3_REGION", "STORAGE_S3_USE_SSL", "STORAGE_S3_FORCE_PATH_STYLE",
		"IPFS_REFERENCE_RPC_URL", "IPFS_REFERENCE_RPC_TOKEN_FILE", "IPFS_REFERENCE_ENROLL_INTERVAL",
		"IPFS_REFERENCE_ENROLL_RETRY_FAILED_AFTER", "IPFS_REFERENCE_ENROLL_RETRY_PERMANENT_AFTER",
		"IPFS_REFERENCE_ENROLL_PASS_TIMEOUT",
	}
	for _, k := range *asked {
		if !slices.Contains(allowed, k) {
			t.Errorf("read %s, which is not one of the enroller's variables", k)
		}
	}
	got := slices.Clone(IPFSReferenceEnrollKeys)
	slices.Sort(got)
	slices.Sort(allowed)
	if !slices.Equal(got, allowed) {
		t.Errorf("IPFSReferenceEnrollKeys = %v, want exactly %v", got, allowed)
	}
}

func TestLoadIPFSReferenceEnrollRefuses(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://x@db/v", "STORAGE_LOCAL_ROOT": "/data/media",
		"IPFS_REFERENCE_RPC_URL": "http://10.0.0.2:5001", "IPFS_REFERENCE_RPC_TOKEN_FILE": "/run/secrets/rpc"}
	for name, c := range map[string]struct{ key, value string }{
		"no database":         {"DATABASE_URL", ""},
		"no rpc url":          {"IPFS_REFERENCE_RPC_URL", ""},
		"no token file":       {"IPFS_REFERENCE_RPC_TOKEN_FILE", ""},
		"relative token":      {"IPFS_REFERENCE_RPC_TOKEN_FILE", "rpc.token"},
		"bad interval":        {"IPFS_REFERENCE_ENROLL_INTERVAL", "often"},
		"tiny interval":       {"IPFS_REFERENCE_ENROLL_INTERVAL", "1s"},
		"bad retry":           {"IPFS_REFERENCE_ENROLL_RETRY_FAILED_AFTER", "soon"},
		"permanent < failed":  {"IPFS_REFERENCE_ENROLL_RETRY_PERMANENT_AFTER", "1h"},
		"negative retry":      {"IPFS_REFERENCE_ENROLL_RETRY_FAILED_AFTER", "-1h"},
		"bad backend":         {"STORAGE_BACKEND", "ftp"},
		"bad pass timeout":    {"IPFS_REFERENCE_ENROLL_PASS_TIMEOUT", "forever"},
		"timeout < interval":  {"IPFS_REFERENCE_ENROLL_PASS_TIMEOUT", "1m"},
		"bad log level":       {"LOG_LEVEL", "loud"},
		"s3 without a bucket": {"STORAGE_BACKEND", "s3"},
	} {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		env[c.key] = c.value
		lookup, _ := recordingLookup(env)
		if _, err := LoadIPFSReferenceEnroll(lookup); err == nil || !strings.Contains(err.Error(), "config:") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
