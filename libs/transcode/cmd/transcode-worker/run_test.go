package main

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/awesome-goose/goose/modules/queues"
	"github.com/awesome-goose/goose/modules/queues/migrations"
	"github.com/awesome-goose/goose/modules/sql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/fs"
	"github.com/thescaffold/gox-packages/libs/outbox"
	"github.com/thescaffold/gox-packages/libs/transcode"
)

// The whole program, started before its host has made the queue tables.
func TestRun_WaitsForTheHostThenWorks(t *testing.T) {
	dsn := os.Getenv("TRANSCODE_WORKER_TEST_DB_URL")
	if dsn == "" {
		t.Skip("TRANSCODE_WORKER_TEST_DB_URL not set; skipping Postgres test")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := db.DB()
	defer func() { _ = pool.Close() }()
	if err := db.Migrator().DropTable(&transcode.Job{}, &outbox.Event{}, &queues.QueueLog{}, &queues.QueueJob{}, &queues.QueueQueue{}); err != nil {
		t.Fatal(err)
	}
	files := t.TempDir()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ended := make(chan error, 1)
	go func() {
		ended <- run(ctx, env(map[string]string{"DATABASE_URL": dsn, "BLOBS_BACKEND": "fs", "BLOBS_FS_ROOT": files, "TRANSCODE_KINDS": "audio",
			"TRANSCODE_TMP": filepath.Join(t.TempDir(), "work"), "PATH": os.Getenv("PATH")}))
	}()
	time.Sleep(time.Second)
	for _, m := range migrations.Migrations() {
		if err := m.Run(sql.NewQuery(db)); err != nil {
			t.Fatal(err)
		}
	}

	sound := filepath.Join(t.TempDir(), "s.wav")
	if o, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=2", sound).CombinedOutput(); err != nil {
		t.Fatalf("%s", o)
	}
	f, err := os.Open(sound)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, err := fs.New(files, fs.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(t.Context(), "ws/a/s", f, objectstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	var job *transcode.Job
	for end := time.Now().Add(20 * time.Second); job == nil && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		job, err = transcode.Submit(db, transcode.Request{WorkspaceID: "a", Kind: transcode.KindAudio, SourceKey: "ws/a/s", OutputPrefix: "ws/a/out"})
	}
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(30 * time.Second); job.FinishedAt == nil; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%+v", job)
		}
		if job, err = transcode.Get(db, "a", job.ID); err != nil {
			t.Fatal(err)
		}
	}
	r, err := job.Results()
	if err != nil || math.Abs(r.Duration-2) > 0.2 {
		t.Fatalf("%+v %v", job, err)
	}
	stop()
	select {
	case err := <-ended:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop")
	}
}
