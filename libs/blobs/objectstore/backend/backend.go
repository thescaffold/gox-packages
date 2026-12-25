// Package backend selects the ObjectStore driver from configuration
// (BLOBS_BACKEND=postgres|fs|s3, default postgres; TRD §6.10). No caller names
// a backend: they receive an objectstore.ObjectStore.
package backend

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/fs"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/pg"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/s3"
)

// Config is the resolved configuration.
type Config struct {
	Backend            string  // postgres (default) | fs | s3
	FSRoot             string  // fs only
	DB                 *sql.DB // postgres only: the DEDICATED blob pool
	Schema             string
	MasterKey          []byte
	PresignSecret      []byte
	MaxObjectSize      int64
	MaxConcurrentReads int
	Quota              func(ctx context.Context, workspaceID string) (int64, bool)
	S3                 S3Config // s3 only
}

// S3Config says which bucket the s3 driver writes to. PresignSecret and
// MaxObjectSize come from Config, as for every driver.
type S3Config struct {
	Bucket          string
	Region          string // default us-east-1
	Endpoint        string // empty: AWS S3 in Region
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	PathStyle       bool   // always on when Endpoint is set
	Prefix          string // puts every key under a prefix inside the bucket
}

// FromEnv reads BLOBS_* variables through get (os.Getenv in production). Key
// material is 64 hex characters (BLOBS_MASTER_KEY, 32 bytes) and at least 16
// characters (BLOBS_PRESIGN_SECRET). Unset values are left zero so Open can
// reject what its backend requires; nothing is silently defaulted to an
// insecure value. The bucket is read from S3_* variables, and only when
// BLOBS_BACKEND=s3, so S3 settings another part of the host uses are left alone.
func FromEnv(get func(string) string) (Config, error) {
	c := Config{Backend: strings.ToLower(strings.TrimSpace(get("BLOBS_BACKEND"))), FSRoot: get("BLOBS_FS_ROOT"), Schema: get("BLOBS_SCHEMA")}
	if c.Backend == "" {
		c.Backend = "postgres"
	}
	switch c.Backend {
	case "postgres", "fs", "s3":
	default:
		return Config{}, fmt.Errorf("backend: BLOBS_BACKEND=%q is not one of postgres, fs, s3", c.Backend)
	}
	if v := get("BLOBS_MASTER_KEY"); v != "" {
		k, err := hex.DecodeString(v)
		if err != nil || len(k) != 32 {
			return Config{}, errors.New("backend: BLOBS_MASTER_KEY must be 64 hex characters (32 bytes)")
		}
		c.MasterKey = k
	}
	if v := get("BLOBS_PRESIGN_SECRET"); v != "" {
		if len(v) < 16 {
			return Config{}, errors.New("backend: BLOBS_PRESIGN_SECRET must be at least 16 characters")
		}
		c.PresignSecret = []byte(v)
	}
	for _, p := range []struct {
		env string
		dst *int64
	}{{"BLOBS_MAX_OBJECT_SIZE", &c.MaxObjectSize}} {
		if v := get(p.env); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return Config{}, fmt.Errorf("backend: %s must be a positive integer", p.env)
			}
			*p.dst = n
		}
	}
	if v := get("BLOBS_MAX_CONCURRENT_READS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return Config{}, errors.New("backend: BLOBS_MAX_CONCURRENT_READS must be a positive integer")
		}
		c.MaxConcurrentReads = n
	}
	if c.Backend == "s3" {
		c.S3 = S3Config{
			Bucket: get("S3_BUCKET"), Region: get("S3_REGION"), Endpoint: get("S3_ENDPOINT"),
			AccessKeyID: get("S3_ACCESS_KEY_ID"), SecretAccessKey: get("S3_SECRET_ACCESS_KEY"), SessionToken: get("S3_SESSION_TOKEN"),
			Prefix: get("S3_PREFIX"),
		}
		if v := strings.TrimSpace(get("S3_PATH_STYLE")); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return Config{}, fmt.Errorf("backend: S3_PATH_STYLE=%q must be true or false", v)
			}
			c.S3.PathStyle = b
		}
	}
	return c, nil
}

// Open builds the configured store. The Postgres backend also runs its
// (idempotent) migration.
func Open(ctx context.Context, c Config) (objectstore.ObjectStore, error) {
	switch c.Backend {
	case "postgres":
		if c.DB == nil {
			return nil, errors.New("backend: postgres needs a database pool")
		}
		if len(c.MasterKey) != 32 {
			return nil, errors.New("backend: postgres needs BLOBS_MASTER_KEY (64 hex characters)")
		}
		if err := pg.Migrate(ctx, c.DB, c.Schema); err != nil {
			return nil, err
		}
		return pg.New(pg.Config{DB: c.DB, Schema: c.Schema, MasterKey: c.MasterKey, PresignSecret: c.PresignSecret,
			MaxObjectSize: c.MaxObjectSize, MaxConcurrentReads: c.MaxConcurrentReads, Quota: c.Quota})
	case "fs":
		if c.FSRoot == "" {
			return nil, errors.New("backend: fs needs BLOBS_FS_ROOT")
		}
		return fs.New(c.FSRoot, fs.Config{MaxObjectSize: c.MaxObjectSize, PresignSecret: c.PresignSecret})
	case "s3":
		return openS3(c)
	}
	return nil, fmt.Errorf("backend: unknown backend %q (resolve it with FromEnv)", c.Backend)
}

// openS3 says everything that is missing at once, by the variable that sets it.
func openS3(c Config) (objectstore.ObjectStore, error) {
	var missing []string
	for _, r := range []struct{ env, v string }{
		{"S3_BUCKET", c.S3.Bucket}, {"S3_ACCESS_KEY_ID", c.S3.AccessKeyID}, {"S3_SECRET_ACCESS_KEY", c.S3.SecretAccessKey},
		{"BLOBS_PRESIGN_SECRET", string(c.PresignSecret)},
	} {
		if r.v == "" {
			missing = append(missing, r.env)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("backend: s3 needs %s", strings.Join(missing, ", "))
	}
	if c.S3.Endpoint != "" {
		// The driver keeps only the scheme and host, so anything else here would be dropped
		// silently (a bucket in the path, most often). The value is not echoed: it may hold a password.
		u, err := url.Parse(c.S3.Endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, errors.New("backend: S3_ENDPOINT must be an http(s) URL such as https://s3.example.com")
		}
		if u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("backend: S3_ENDPOINT must be the service's scheme and host only: the bucket goes in S3_BUCKET, the keys in S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY")
		}
	}
	st, err := s3.New(s3.Config{
		Endpoint: c.S3.Endpoint, Region: c.S3.Region, Bucket: c.S3.Bucket,
		AccessKeyID: c.S3.AccessKeyID, SecretAccessKey: c.S3.SecretAccessKey, SessionToken: c.S3.SessionToken,
		PathStyle: c.S3.PathStyle, Prefix: c.S3.Prefix, PresignSecret: c.PresignSecret, MaxObjectSize: c.MaxObjectSize,
	})
	if err != nil {
		return nil, fmt.Errorf("backend: %w", err)
	}
	return st, nil
}
