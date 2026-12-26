package transcode

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/awesome-goose/goose/modules/queues"
	"github.com/awesome-goose/goose/modules/queues/migrations"
	"github.com/awesome-goose/goose/modules/sql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/backend"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/s3/s3test"
	"github.com/thescaffold/gox-packages/libs/outbox"
)

const place = "+06.5244+003.3792/" // a location, in the form phones write it

// needTools skips a test whose programs are missing, or fails it when
// TRANSCODE_TEST_TOOLS=required.
func needTools(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			if os.Getenv("TRANSCODE_TEST_TOOLS") == "required" {
				t.Fatalf("%s is not installed", n)
			}
			t.Skipf("%s is not installed", n)
		}
	}
}

// testDB gives each test empty tables in the database TRANSCODE_TEST_DB_URL names.
func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TRANSCODE_TEST_DB_URL")
	if dsn == "" {
		t.Skip("TRANSCODE_TEST_DB_URL not set; skipping Postgres test")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := db.DB()
	t.Cleanup(func() { _ = pool.Close() })
	for _, name := range []string{"TranscodeJobs", "EventOutbox", "QueueLogs", "QueueJobs", "QueueQueues"} {
		if err := db.Exec(`DROP TABLE IF EXISTS "` + name + `"`).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range migrations.Migrations() {
		if err := m.Run(sql.NewQuery(db)); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // twice: they run at every boot
		if err := errors.Join(Migrate(db), outbox.Migrate(db)); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// bench is a worker with its database and a bucket.
type bench struct {
	*Worker
	t      *testing.T
	bucket *s3test.Server
}

func newBench(t *testing.T) *bench {
	db := testDB(t)
	srv := s3test.New("media", "AKID", "secret-key-for-tests", "eu-west-1")
	t.Cleanup(srv.Close)
	c, err := backend.FromEnv(func(k string) string {
		return map[string]string{"BLOBS_BACKEND": "s3", "BLOBS_PRESIGN_SECRET": "0123456789abcdef", "S3_BUCKET": "media", "S3_REGION": "eu-west-1",
			"S3_ENDPOINT": srv.URL, "S3_ACCESS_KEY_ID": "AKID", "S3_SECRET_ACCESS_KEY": "secret-key-for-tests"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := backend.Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	t.Cleanup(func() {
		if left, _ := os.ReadDir(tmp); len(left) > 0 {
			t.Errorf("the temporary folder still holds %v", left)
		}
	})
	return &bench{t: t, bucket: srv, Worker: &Worker{DB: db, Store: st, TempDir: tmp, PollInterval: 50 * time.Millisecond,
		heartbeat: 50 * time.Millisecond, Log: slog.New(slog.NewTextHandler(testWriter{t}, nil))}}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}

func (b *bench) put(key string, data []byte) {
	b.t.Helper()
	if _, err := b.Store.Put(b.t.Context(), key, bytes.NewReader(data), objectstore.PutOptions{}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) get(key string) []byte {
	b.t.Helper()
	rc, _, err := b.Store.Get(b.t.Context(), key, nil)
	if err != nil {
		b.t.Fatalf("%s: %v", key, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		b.t.Fatal(err)
	}
	return data
}

// submit uploads data for workspace "a" and submits a job for it.
func (b *bench) submit(k Kind, data []byte) *Job {
	b.t.Helper()
	b.put("ws/a/up/source", data)
	j, err := Submit(b.DB, Request{WorkspaceID: "a", Kind: k, SourceKey: "ws/a/up/source", OutputPrefix: "ws/a/media", Ref: "res-1"})
	if err != nil {
		b.t.Fatal(err)
	}
	return j
}

func (b *bench) reload(j *Job) *Job {
	b.t.Helper()
	got, err := Get(b.DB, j.WorkspaceID, j.ID)
	if err != nil {
		b.t.Fatal(err)
	}
	return got
}

// work starts the queue's workers and waits for the job to end.
func (b *bench) work(j *Job) *Job {
	b.t.Helper()
	q := queues.NewQueue(b.DB, nil)
	for _, h := range b.Handlers() {
		q.Process(h)
	}
	defer q.Shutdown()
	for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if got := b.reload(j); got.FinishedAt != nil {
			return got
		}
	}
	b.t.Fatalf("still %+v", b.reload(j))
	return nil
}

// run does one try without the queue.
func (b *bench) run(j *Job) *Job {
	b.t.Helper()
	if _, err := b.Run(b.t.Context(), j.ID); err != nil {
		b.t.Fatal(err)
	}
	return b.reload(j)
}

// written is what the job has in the bucket.
func (b *bench) written(j *Job) (out []string) {
	for _, k := range b.bucket.Keys() {
		if strings.HasPrefix(k, j.Root()+"/") {
			out = append(out, strings.TrimPrefix(k, j.Root()+"/"))
		}
	}
	return out
}

func (b *bench) events() []string {
	b.t.Helper()
	var names []string
	if err := b.DB.Model(&outbox.Event{}).Order("seq").Pluck("name", &names).Error; err != nil {
		b.t.Fatal(err)
	}
	return names
}

func (b *bench) wantFailed(j *Job, code string) {
	b.t.Helper()
	if j.Status != StatusFailed || j.FailureCode != code || j.FailureReason == "" || j.FinishedAt == nil {
		b.t.Fatalf("%s %q %q, want failed %q", j.Status, j.FailureCode, j.FailureReason, code)
	}
	if left := b.written(j); len(left) > 0 {
		b.t.Fatalf("a failed job left %v", left)
	}
	if ev := b.events(); len(ev) == 0 || ev[len(ev)-1] != EventFailed {
		b.t.Fatalf("events %v", ev)
	}
}

// ffmpeg makes a sample.
func ffmpeg(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	needTools(t, "ffmpeg", "ffprobe")
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.CommandContext(t.Context(), "ffmpeg", append(append([]string{"-v", "error", "-y"}, args...), out)...)
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, o)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sample(t *testing.T, size, rate string) []byte {
	return ffmpeg(t, "in.mp4", "-f", "lavfi", "-i", "testsrc2=size="+size+":rate="+rate+":duration=7", "-f", "lavfi", "-i", "sine=frequency=440:duration=7",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-metadata", "location="+place, "-metadata", "title=Private title", "-movflags", "+use_metadata_tags")
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	names := slices.Sorted(maps.Keys(files))
	if i := slices.Index(names, "mimetype"); i > 0 { // OpenDocument wants it first
		names = slices.Insert(slices.Delete(names, i, i+1), 0, "mimetype")
	}
	for _, n := range names {
		w, err := z.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, files[n])
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// program writes a stand-in for a tool.
func program(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// brokenStore fails every read.
type brokenStore struct{ objectstore.ObjectStore }

func (brokenStore) Get(context.Context, string, *objectstore.Range) (io.ReadCloser, objectstore.ObjectInfo, error) {
	return nil, objectstore.ObjectInfo{}, errors.New("connection reset")
}
