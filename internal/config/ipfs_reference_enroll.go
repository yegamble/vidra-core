package config

import (
	"errors"
	"path/filepath"
	"strings"
	"time"
)

// IPFSReferenceEnrollKeys is every variable LoadIPFSReferenceEnroll reads, and
// nothing else. The enroller is the only process given the reference node's
// add-capable token (spec §0.3), so these keys live here and never in LoadFrom:
// the api and worker containers must not gain them, and meta's validate checks
// that every key LoadFrom reads has a Compose consumer in those containers.
var IPFSReferenceEnrollKeys = []string{
	"DATABASE_URL", "LOG_LEVEL", "LOG_FORMAT", "STORAGE_BACKEND", "STORAGE_LOCAL_ROOT",
	"STORAGE_S3_ENDPOINT", "STORAGE_S3_READ_ENDPOINT", "STORAGE_S3_BUCKET", "STORAGE_S3_ACCESS_KEY",
	"STORAGE_S3_SECRET_KEY", "STORAGE_S3_REGION", "STORAGE_S3_USE_SSL", "STORAGE_S3_FORCE_PATH_STYLE",
	"IPFS_REFERENCE_RPC_URL", "IPFS_REFERENCE_RPC_TOKEN_FILE", "IPFS_REFERENCE_ENROLL_INTERVAL",
	"IPFS_REFERENCE_ENROLL_RETRY_FAILED_AFTER", "IPFS_REFERENCE_ENROLL_RETRY_PERMANENT_AFTER",
	"IPFS_REFERENCE_ENROLL_PASS_TIMEOUT",
}

// MinIPFSReferenceEnrollInterval stops a typo from turning the loop into a
// tight one against the bucket and the node.
const MinIPFSReferenceEnrollInterval = 10 * time.Second

// IPFSReferenceEnroll is the enroller's configuration. Config carries only the
// database, storage and logging fields; the rest are the enroller's own.
type IPFSReferenceEnroll struct {
	*Config
	RPCURL, RPCTokenFile                            string
	Interval, RetryFailedAfter, RetryPermanentAfter time.Duration
	// PassTimeout bounds one pass plus its withdrawal pass: the node client has
	// no timeout of its own, so a stalled add or pin would otherwise hang the
	// loop while the lock stays held.
	PassTimeout time.Duration
}

// LoadIPFSReferenceEnroll is the ipfs-reference-enroll subcommand's loader. It
// reads only IPFSReferenceEnrollKeys. The retry delays' floors belong to the
// enroll package and are checked by the subcommand, not duplicated here.
func LoadIPFSReferenceEnroll(lookup func(key string) (string, bool)) (*IPFSReferenceEnroll, error) {
	p := &envParser{lookup: lookup}
	c := &IPFSReferenceEnroll{Config: &Config{
		DatabaseURL: strings.TrimSpace(p.Str("DATABASE_URL", "")),
		LogLevel:    strings.ToLower(p.Str("LOG_LEVEL", "info")),
		LogFormat:   strings.ToLower(p.Str("LOG_FORMAT", "json")),
	},
		RPCURL:              strings.TrimSpace(p.Str("IPFS_REFERENCE_RPC_URL", "")),
		RPCTokenFile:        strings.TrimSpace(p.Str("IPFS_REFERENCE_RPC_TOKEN_FILE", "")),
		Interval:            p.Duration("IPFS_REFERENCE_ENROLL_INTERVAL", 5*time.Minute),
		RetryFailedAfter:    p.Duration("IPFS_REFERENCE_ENROLL_RETRY_FAILED_AFTER", 6*time.Hour),
		RetryPermanentAfter: p.Duration("IPFS_REFERENCE_ENROLL_RETRY_PERMANENT_AFTER", 7*24*time.Hour),
		PassTimeout:         p.Duration("IPFS_REFERENCE_ENROLL_PASS_TIMEOUT", time.Hour),
	}
	c.readPrimaryStorage(p)
	if err := p.Err(); err != nil {
		return nil, err
	}
	var errs []error
	add := func(err error) { errs = append(errs, err) }
	if c.DatabaseURL == "" {
		add(varErrorf("DATABASE_URL", "config: DATABASE_URL is required"))
	}
	if c.RPCURL == "" {
		add(varErrorf("IPFS_REFERENCE_RPC_URL", "config: IPFS_REFERENCE_RPC_URL is required: the reference node's RPC, http://host:port"))
	}
	if !filepath.IsAbs(c.RPCTokenFile) {
		add(varErrorf("IPFS_REFERENCE_RPC_TOKEN_FILE", "config: IPFS_REFERENCE_RPC_TOKEN_FILE must be the absolute path of the node's RPC token file"))
	}
	if c.Interval < MinIPFSReferenceEnrollInterval {
		add(varErrorf("IPFS_REFERENCE_ENROLL_INTERVAL", "config: IPFS_REFERENCE_ENROLL_INTERVAL must be at least %s", MinIPFSReferenceEnrollInterval))
	}
	if c.PassTimeout < c.Interval {
		add(varErrorf("IPFS_REFERENCE_ENROLL_PASS_TIMEOUT", "config: IPFS_REFERENCE_ENROLL_PASS_TIMEOUT must be at least IPFS_REFERENCE_ENROLL_INTERVAL"))
	}
	if c.RetryFailedAfter <= 0 || c.RetryPermanentAfter < c.RetryFailedAfter {
		add(varErrorf("IPFS_REFERENCE_ENROLL_RETRY_PERMANENT_AFTER",
			"config: IPFS_REFERENCE_ENROLL_RETRY_FAILED_AFTER must be positive and at most IPFS_REFERENCE_ENROLL_RETRY_PERMANENT_AFTER"))
	}
	c.validateLogging(add)
	c.validatePrimaryStorage(add)
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}
