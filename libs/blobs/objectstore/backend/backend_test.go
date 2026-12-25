package backend_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/backend"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/s3/s3test"
)

var key64 = strings.Repeat("ab", 32) // 64 hex chars = 32 bytes

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestFromEnv_DefaultsToPostgres(t *testing.T) {
	c, err := backend.FromEnv(env(map[string]string{"BLOBS_MASTER_KEY": key64, "BLOBS_PRESIGN_SECRET": "0123456789abcdef0123"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend != "postgres" || len(c.MasterKey) != 32 {
		t.Fatalf("%+v", c)
	}
}

func TestFromEnv_ParsesEverything(t *testing.T) {
	c, err := backend.FromEnv(env(map[string]string{
		"BLOBS_BACKEND": "FS", "BLOBS_FS_ROOT": "/var/blobs", "BLOBS_MAX_OBJECT_SIZE": "5242880",
		"BLOBS_MASTER_KEY": key64, "BLOBS_PRESIGN_SECRET": "0123456789abcdef0123", "BLOBS_MAX_CONCURRENT_READS": "4",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend != "fs" || c.FSRoot != "/var/blobs" || c.MaxObjectSize != 5<<20 || c.MaxConcurrentReads != 4 {
		t.Fatalf("%+v", c)
	}
}

func TestFromEnv_RejectsBadValues(t *testing.T) {
	for name, m := range map[string]map[string]string{
		"unknown backend":  {"BLOBS_BACKEND": "floppy"},
		"short master key": {"BLOBS_MASTER_KEY": "abcd"},
		"non-hex key":      {"BLOBS_MASTER_KEY": strings.Repeat("zz", 32)},
		"bad size":         {"BLOBS_MAX_OBJECT_SIZE": "lots"},
		"negative size":    {"BLOBS_MAX_OBJECT_SIZE": "-1"},
		"short secret":     {"BLOBS_PRESIGN_SECRET": "short"},
	} {
		if _, err := backend.FromEnv(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOpen_FS(t *testing.T) {
	st, err := backend.Open(context.Background(), backend.Config{Backend: "fs", FSRoot: t.TempDir(), PresignSecret: []byte("0123456789abcdef0123")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(t.Context(), "ws/a/k", strings.NewReader("x"), objectstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestOpen_FailsClearlyWhenMisconfigured(t *testing.T) {
	ctx := context.Background()
	if _, err := backend.Open(ctx, backend.Config{Backend: "postgres"}); err == nil {
		t.Fatal("postgres with no database / key was accepted")
	}
	if _, err := backend.Open(ctx, backend.Config{Backend: "postgres", DB: &sql.DB{}}); err == nil {
		t.Fatal("postgres with no master key was accepted")
	}
	if _, err := backend.Open(ctx, backend.Config{Backend: "fs"}); err == nil {
		t.Fatal("fs with no root was accepted")
	}
	if _, err := backend.Open(ctx, backend.Config{Backend: ""}); err == nil {
		t.Fatal("an empty backend must be resolved by FromEnv, not guessed by Open")
	}
}

func s3Env(srv *s3test.Server) map[string]string {
	return map[string]string{
		"BLOBS_BACKEND": "s3", "BLOBS_PRESIGN_SECRET": "0123456789abcdef0123",
		"S3_BUCKET": "media", "S3_REGION": "eu-west-1", "S3_ENDPOINT": srv.URL, "S3_PREFIX": "prod",
		"S3_ACCESS_KEY_ID": "AKID", "S3_SECRET_ACCESS_KEY": "secret-key-for-tests",
	}
}

func openEnv(m map[string]string) (objectstore.ObjectStore, error) {
	c, err := backend.FromEnv(env(m))
	if err != nil {
		return nil, err
	}
	return backend.Open(context.Background(), c)
}

func TestOpen_S3FromEnv(t *testing.T) {
	srv := s3test.New("media", "AKID", "secret-key-for-tests", "eu-west-1")
	defer srv.Close()
	st, err := openEnv(s3Env(srv))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	mine, err := objectstore.ForWorkspace(st, "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mine.Put(ctx, "ws/a/film", strings.NewReader("bytes"), objectstore.PutOptions{MediaType: "video/mp4"}); err != nil {
		t.Fatal(err)
	}
	if got := srv.Keys(); len(got) != 1 || got[0] != "prod/ws/a/film" {
		t.Fatalf("the bucket holds %v, want the object under S3_PREFIX", got)
	}

	// A browser can fetch and send bytes with nothing but the URL...
	u, err := objectstore.DirectGet(ctx, mine, "ws/a/film", objectstore.PresignOptions{TTL: 5 * time.Minute, Filename: `my "film".mp4`})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "bytes" {
		t.Fatalf("GET = %d %q", resp.StatusCode, body)
	}
	up, err := objectstore.DirectPut(ctx, mine, "ws/a/new", "video/mp4", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, up, strings.NewReader("sent"))
	req.Header.Set("Content-Type", "video/mp4")
	if resp, err = http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("PUT: %v %v", resp, err)
	}
	_ = resp.Body.Close()

	// ...but a confined store signs nothing outside its workspace.
	if _, err := objectstore.DirectGet(ctx, mine, "ws/b/film", objectstore.PresignOptions{}); !errors.Is(err, objectstore.ErrForbidden) {
		t.Fatalf("DirectGet for another workspace: %v", err)
	}
	if _, err := objectstore.DirectPut(ctx, mine, "ws/b/film", "", 0); !errors.Is(err, objectstore.ErrForbidden) {
		t.Fatalf("DirectPut for another workspace: %v", err)
	}
}

func TestDirectURLs_NeedADriverThatHasThem(t *testing.T) {
	st, err := backend.Open(t.Context(), backend.Config{Backend: "fs", FSRoot: t.TempDir(), PresignSecret: []byte("0123456789abcdef0123")})
	if err != nil {
		t.Fatal(err)
	}
	mine, _ := objectstore.ForWorkspace(st, "a")
	for _, s := range []objectstore.ObjectStore{st, mine} {
		if _, err := objectstore.DirectPut(t.Context(), s, "ws/a/k", "", 0); !errors.Is(err, objectstore.ErrNoDirectURL) {
			t.Fatalf("DirectPut on fs: %v", err)
		}
		if _, err := objectstore.DirectGet(t.Context(), s, "ws/a/k", objectstore.PresignOptions{}); !errors.Is(err, objectstore.ErrNoDirectURL) {
			t.Fatalf("DirectGet on fs: %v", err)
		}
	}
}

func TestOpen_S3SaysWhatIsMissing(t *testing.T) {
	srv := s3test.New("media", "AKID", "secret-key-for-tests", "eu-west-1")
	defer srv.Close()
	_, err := openEnv(map[string]string{"BLOBS_BACKEND": "s3"})
	for _, name := range []string{"S3_BUCKET", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY", "BLOBS_PRESIGN_SECRET"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%v does not name %s", err, name)
		}
	}
	for name, change := range map[string][2]string{
		"no bucket":              {"S3_BUCKET", ""},
		"no secret key":          {"S3_SECRET_ACCESS_KEY", ""},
		"bad path style":         {"S3_PATH_STYLE", "maybe"},
		"endpoint with a bucket": {"S3_ENDPOINT", "https://s3.example.com/media"},
		"endpoint with a login":  {"S3_ENDPOINT", "https://user:hunter2@s3.example.com"},
		"endpoint not a URL":     {"S3_ENDPOINT", "s3.example.com"},
	} {
		m := s3Env(srv)
		m[change[0]] = change[1]
		_, err := openEnv(m)
		if err == nil || !strings.Contains(err.Error(), change[0]) {
			t.Errorf("%s: %v (must name %s)", name, err, change[0])
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error repeats a password: %v", name, err)
		}
	}
	// S3 settings are only read for the s3 backend.
	if _, err := backend.FromEnv(env(map[string]string{"BLOBS_BACKEND": "fs", "S3_PATH_STYLE": "maybe"})); err != nil {
		t.Fatal(err)
	}
}
