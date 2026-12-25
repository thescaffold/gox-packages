// Command transcode-worker takes jobs from the transcode queue and converts
// them. It shares the host's database (jobs, queue, outbox) and object store,
// and is configured by environment variables: see the package's README.
//
// It stops cleanly on SIGTERM: a job it could not finish goes back to the
// queue, without losing a try.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/awesome-goose/goose/modules/queues"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/thescaffold/gox-packages/libs/blobs/objectstore/backend"
	"github.com/thescaffold/gox-packages/libs/blobs/tool"
	"github.com/thescaffold/gox-packages/libs/outbox"
	"github.com/thescaffold/gox-packages/libs/transcode"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv); err != nil && ctx.Err() == nil {
		slog.Error("transcode-worker: stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, get func(string) string) error {
	if err := hideSecrets(); err != nil {
		return fmt.Errorf("protect the environment: %w", err)
	}
	c, err := fromEnv(get)
	if err != nil {
		return err
	}
	w := &c.worker
	if err := installed(w); err != nil {
		return err
	}
	if w.Isolate, err = isolation(ctx, c.isolate); err != nil {
		return err
	}
	if err := clearOld(w.TempDir, 24*time.Hour); err != nil {
		return err
	}

	db, closeDB, err := open(ctx, c.dsn)
	if err != nil {
		return err
	}
	defer closeDB()
	if c.blobs.Backend == "postgres" { // its own pool, so large reads do not hold up the queue
		pool, closePool, err := open(ctx, c.dsn)
		if err != nil {
			return err
		}
		defer closePool()
		if c.blobs.DB, err = pool.DB(); err != nil {
			return err
		}
		c.blobs.DB.SetMaxOpenConns(8)
	}
	w.DB = db
	if w.Store, err = backend.Open(ctx, c.blobs); err != nil {
		return err
	}
	if err := transcode.Migrate(db); err != nil {
		return err
	}
	if err := outbox.Migrate(db); err != nil {
		return err
	}
	if err := waitForQueue(ctx, db); err != nil {
		return err
	}

	q := queues.NewQueue(db, nil)
	for _, h := range w.Handlers() {
		q.Process(h)
	}
	slog.Info("transcode-worker: ready", "kinds", w.Kinds, "concurrency", w.Concurrency, "storage", c.blobs.Backend, "isolated", w.Isolate)
	<-ctx.Done()
	slog.Info("transcode-worker: stopping")
	q.Shutdown()
	return nil
}

func open(ctx context.Context, dsn string) (*gorm.DB, func(), error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.New(slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
		logger.Config{LogLevel: logger.Error, IgnoreRecordNotFoundError: true, ParameterizedQueries: true})})
	if err != nil {
		return nil, nil, errors.New("cannot connect to the database (check DB_*)") // the driver's error can repeat the DSN
	}
	s, err := db.DB()
	if err != nil {
		return nil, nil, err
	}
	return db, func() { _ = s.Close() }, s.PingContext(ctx)
}

// waitForQueue waits for the host to make the queue tables: they are its, and
// on a first deployment the worker may be up before them.
func waitForQueue(ctx context.Context, db *gorm.DB) error {
	for told := false; ; told = true {
		m := db.WithContext(ctx).Migrator()
		if m.HasTable(&queues.QueueQueue{}) && m.HasTable(&queues.QueueJob{}) && m.HasTable(&queues.QueueLog{}) && m.HasColumn(&queues.QueueJob{}, "lease_until") {
			return nil
		}
		if !told {
			slog.Info("transcode-worker: waiting for the host to create the queue tables")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// installed fails at once when a program these kinds need is missing, rather
// than on somebody's upload.
func installed(w *transcode.Worker) error {
	need := map[transcode.Kind][]string{
		transcode.KindVideo: {w.Tools.FFmpeg, w.Tools.FFprobe}, transcode.KindAudio: {w.Tools.FFmpeg, w.Tools.FFprobe},
		transcode.KindImage: {w.Tools.CWebP, w.Tools.AVIFEnc}, transcode.KindDocument: {w.Tools.Soffice},
	}
	for _, k := range w.Kinds {
		for _, p := range need[k] {
			if _, err := exec.LookPath(p); err != nil {
				return fmt.Errorf("%s is not installed; %s jobs need it (install it, or leave %s out of TRANSCODE_KINDS)", p, k, k)
			}
		}
	}
	return nil
}

func isolation(ctx context.Context, mode string) (bool, error) {
	if mode == "off" {
		return false, nil
	}
	err := tool.CanIsolate(ctx)
	if err == nil {
		return true, nil
	}
	if mode == "on" {
		return false, err
	}
	slog.Warn("transcode-worker: the converters run with network access: this system does not allow isolating them; limit the container's network instead", "error", err)
	return false, nil
}

// clearOld removes what a killed worker left in the temporary folder.
func clearOld(dir string, age time.Duration) error {
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	left, err := filepath.Glob(filepath.Join(dir, "transcode-*"))
	if err != nil {
		return err
	}
	for _, p := range left {
		if i, err := os.Lstat(p); err == nil && i.IsDir() && time.Since(i.ModTime()) > age {
			_ = os.RemoveAll(p)
		}
	}
	return nil
}
