package config

import (
	"slices"
	"strings"
	"testing"
)

// recordingLookup serves env and records every key asked for.
func recordingLookup(env map[string]string) (func(string) (string, bool), *[]string) {
	var asked []string
	return func(k string) (string, bool) {
		asked = append(asked, k)
		v, ok := env[k]
		return v, ok
	}, &asked
}

func TestLoadIPFSReferenceOriginReadsOnlyItsKeys(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL": "postgres://origin@db.example.com/vidra", "IPFS_REFERENCE_ORIGIN_ADDR": "172.30.0.10:8785",
		"STORAGE_BACKEND": "s3", "STORAGE_S3_ENDPOINT": "s3.example.com", "STORAGE_S3_BUCKET": "media",
		"STORAGE_S3_ACCESS_KEY": "ro", "STORAGE_S3_SECRET_KEY": "ro-secret",
	}
	lookup, asked := recordingLookup(env)
	c, err := LoadIPFSReferenceOrigin(lookup)
	if err != nil {
		t.Fatalf("only the origin's variables set: %v", err)
	}
	if c.StorageS3Bucket != "media" || !c.StorageS3UseSSL || c.IPFSReferenceOriginAddr != "172.30.0.10:8785" {
		t.Fatalf("config = %+v", c)
	}
	// A literal, not IPFSReferenceOriginKeys: adding a secret to the loader
	// and to that list together must still fail here, in review.
	allowed := []string{
		"DATABASE_URL", "IPFS_REFERENCE_ORIGIN_ADDR", "LOG_LEVEL", "LOG_FORMAT",
		"STORAGE_BACKEND", "STORAGE_LOCAL_ROOT",
		"STORAGE_S3_ENDPOINT", "STORAGE_S3_READ_ENDPOINT", "STORAGE_S3_BUCKET", "STORAGE_S3_ACCESS_KEY",
		"STORAGE_S3_SECRET_KEY", "STORAGE_S3_REGION", "STORAGE_S3_USE_SSL", "STORAGE_S3_FORCE_PATH_STYLE",
	}
	for _, k := range *asked {
		if !slices.Contains(allowed, k) {
			t.Errorf("read %s, which is not one of the origin's 14 variables", k)
		}
	}
	got := slices.Clone(IPFSReferenceOriginKeys)
	slices.Sort(got)
	slices.Sort(allowed)
	if !slices.Equal(got, allowed) {
		t.Errorf("IPFSReferenceOriginKeys = %v, want exactly %v", got, allowed)
	}
}

func TestLoadIPFSReferenceOriginRefuses(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://x@db/v", "IPFS_REFERENCE_ORIGIN_ADDR": "10.0.0.2:8785",
		"STORAGE_LOCAL_ROOT": "/data/media"}
	for name, c := range map[string]struct{ key, value string }{
		"no database":   {"DATABASE_URL", ""},
		"no addr":       {"IPFS_REFERENCE_ORIGIN_ADDR", ""},
		"wildcard addr": {"IPFS_REFERENCE_ORIGIN_ADDR", "0.0.0.0:8785"},
		"bad backend":   {"STORAGE_BACKEND", "ftp"},
		"s3 no bucket":  {"STORAGE_BACKEND", "s3"},
		"bad bool":      {"STORAGE_S3_USE_SSL", "maybe"},
		"bad log level": {"LOG_LEVEL", "loud"},
	} {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		env[c.key] = c.value
		lookup, _ := recordingLookup(env)
		if _, err := LoadIPFSReferenceOrigin(lookup); err == nil || !strings.Contains(err.Error(), "config:") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
