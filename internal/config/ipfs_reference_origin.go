package config

import (
	"errors"
	"strings"
)

// IPFSReferenceOriginKeys is every variable LoadIPFSReferenceOrigin reads, and
// nothing else. The origin container is given only these, so it never holds the
// token-signing key, the encryption keys, mail or OAuth secrets, or Redis.
var IPFSReferenceOriginKeys = []string{
	"DATABASE_URL", "IPFS_REFERENCE_ORIGIN_ADDR", "LOG_LEVEL", "LOG_FORMAT",
	"STORAGE_BACKEND", "STORAGE_LOCAL_ROOT",
	"STORAGE_S3_ENDPOINT", "STORAGE_S3_READ_ENDPOINT", "STORAGE_S3_BUCKET", "STORAGE_S3_ACCESS_KEY",
	"STORAGE_S3_SECRET_KEY", "STORAGE_S3_REGION", "STORAGE_S3_USE_SSL", "STORAGE_S3_FORCE_PATH_STYLE",
}

// LoadIPFSReferenceOrigin is the ipfs-reference-origin subcommand's loader. It
// reads only IPFSReferenceOriginKeys and returns a Config with just those
// fields set. The storage settings are read and checked by the same code as
// LoadFrom's, so the two cannot drift. DATABASE_URL and the bind address have
// no default.
func LoadIPFSReferenceOrigin(lookup func(key string) (string, bool)) (*Config, error) {
	p := &envParser{lookup: lookup}
	c := &Config{
		DatabaseURL:             strings.TrimSpace(p.Str("DATABASE_URL", "")),
		IPFSReferenceOriginAddr: strings.TrimSpace(p.Str("IPFS_REFERENCE_ORIGIN_ADDR", "")),
		LogLevel:                strings.ToLower(p.Str("LOG_LEVEL", "info")),
		LogFormat:               strings.ToLower(p.Str("LOG_FORMAT", "json")),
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
	if c.IPFSReferenceOriginAddr == "" {
		add(varErrorf("IPFS_REFERENCE_ORIGIN_ADDR", "config: IPFS_REFERENCE_ORIGIN_ADDR is required: the private ip:port to listen on"))
	} else if err := CheckPrivateBindAddr(c.IPFSReferenceOriginAddr); err != nil {
		add(varErrorf("IPFS_REFERENCE_ORIGIN_ADDR", "config: IPFS_REFERENCE_ORIGIN_ADDR %v", err))
	}
	c.validateLogging(add)
	c.validatePrimaryStorage(add)
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}
