package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/transcode"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestFromEnv(t *testing.T) {
	c, err := fromEnv(env(map[string]string{"DB_NAME": "app", "DB_USER": "u", "DB_PASS": "p w'", "BLOBS_BACKEND": "fs", "BLOBS_FS_ROOT": "/data",
		"TRANSCODE_KINDS": "video, audio", "TRANSCODE_MAX_VIDEO_BYTES": "1000", "TRANSCODE_MAX_MINUTES": "90"}))
	if err != nil {
		t.Fatal(err)
	}
	w := c.worker
	if len(w.Kinds) != 2 || w.Kinds[1] != transcode.KindAudio || w.Concurrency != 1 || w.Limits.Source[transcode.KindVideo] != 1000 || w.Limits.Duration != 90*time.Minute {
		t.Fatalf("%+v", w)
	}
	if !strings.Contains(c.dsn, `password='p w\''`) || c.isolate != "auto" || len(c.blobs.PresignSecret) < 16 || w.Tools.FFmpeg != "ffmpeg" {
		t.Fatalf("%+v", c)
	}
}

func TestFromEnv_NamesEverythingWrong(t *testing.T) {
	_, err := fromEnv(env(map[string]string{"BLOBS_BACKEND": "floppy", "TRANSCODE_KINDS": "video,gifs", "TRANSCODE_THREADS": "-1", "TRANSCODE_ISOLATE": "maybe"}))
	for _, want := range []string{"DATABASE_URL", "BLOBS_BACKEND", "gifs", "TRANSCODE_THREADS", "TRANSCODE_ISOLATE"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v does not name %s", err, want)
		}
	}
}

func TestInstalled_NamesTheMissingProgram(t *testing.T) {
	w := &transcode.Worker{Kinds: []transcode.Kind{transcode.KindDocument}, Tools: transcode.Tools{Soffice: "no-such-soffice"}}
	if err := installed(w); err == nil || !strings.Contains(err.Error(), "no-such-soffice") {
		t.Fatal(err)
	}
	w.Kinds = nil
	if err := installed(w); err != nil {
		t.Fatal(err)
	}
}

func TestClearOld_LeavesWhatIsInUse(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"transcode-old", "transcode-new", "other"} {
		if err := os.Mkdir(filepath.Join(dir, n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-48 * time.Hour)
	for _, n := range []string{"transcode-old", "other"} {
		_ = os.Chtimes(filepath.Join(dir, n), past, past)
	}
	if err := clearOld(dir, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 2 || left[0].Name() != "other" || left[1].Name() != "transcode-new" {
		t.Fatalf("%v", left)
	}
}
