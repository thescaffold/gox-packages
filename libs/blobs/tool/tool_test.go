//go:build unix

package tool_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/blobs/tool"
)

// script writes a stand-in program.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "prog")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRun_RefusesArgumentsItWasNotTold(t *testing.T) {
	dir := t.TempDir()
	p := script(t, "touch ran")
	for name, args := range map[string][]string{
		"an unlisted flag":          {"-ok", "-evil"},
		"a path elsewhere":          {"/etc/passwd"},
		"a file: path elsewhere":    {"file:/etc/passwd"},
		"a path that climbs out":    {dir + "/../x"},
		"a neighbour's long prefix": {dir + "x/in"},
		"a relative path out":       {"../secret"},
		"one further in":            {"out/../../secret"},
		"a file: path that climbs":  {"file:../secret"},
		"climbing behind a prefix":  {"concat:../secret"},
		"a path behind a prefix":    {"concat:/etc/passwd"},
		"an address":                {"http://127.0.0.1/x"},
		"NUL":                       {"a\x00b"},
	} {
		if err := tool.Run(t.Context(), tool.Cmd{Path: p, Args: args, Flags: []string{"-ok"}, Dir: dir}); !errors.Is(err, tool.ErrArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Fatal("the program ran")
	}
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Args: []string{"-ok", dir + "/in", "file:" + dir + "/in", "rel", "out/a..b", "pdf:filter", "0:1", "scale=2:2,fps=30"}, Flags: []string{"-ok"}, Dir: dir}); err != nil {
		t.Fatal(err)
	}
}

func TestRun_HidesTheEnvironmentAndStreamsLines(t *testing.T) {
	t.Setenv("DATABASE_PASSWORD", "hunter2")
	var got []string
	err := tool.Run(t.Context(), tool.Cmd{Path: script(t, `echo "pw=$DATABASE_PASSWORD"; echo "x=$X"; printf 'home=%s' "$HOME"`),
		Dir: t.TempDir(), Env: []string{"X=1"}, OnLine: func(s string) { got = append(got, s) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "pw=" || got[1] != "x=1" || got[2] == "home=" {
		t.Fatalf("%q", got)
	}
}

func TestRun_StopsWhatItStarted(t *testing.T) {
	dir := t.TempDir()
	// the program leaves a child behind that would write a file later
	p := script(t, "(sleep 2; touch late) &\nsleep 30")
	start := time.Now()
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Dir: dir, Limits: tool.Limits{Timeout: 300 * time.Millisecond}}); !errors.Is(err, tool.ErrTimeout) {
		t.Fatalf("%v", err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("took %s", d)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := tool.Run(ctx, tool.Cmd{Path: p, Dir: dir}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the caller's own end: %v", err)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "late")); err == nil {
		t.Fatal("a child outlived the program")
	}
}

func TestRun_StopsAProgramThatFillsTheDisk(t *testing.T) {
	err := tool.Run(t.Context(), tool.Cmd{Path: script(t, "while :; do head -c 200000 /dev/zero >> big; sleep 0.05; done"),
		Dir: t.TempDir(), Limits: tool.Limits{DirSize: 1 << 20, Timeout: 20 * time.Second}})
	if !errors.Is(err, tool.ErrOutputTooLarge) {
		t.Fatalf("%v", err)
	}
	// one that finished before the watcher looked is caught too
	err = tool.Run(t.Context(), tool.Cmd{Path: script(t, "head -c 2000000 /dev/zero > big"), Dir: t.TempDir(), Limits: tool.Limits{DirSize: 1 << 20}})
	if !errors.Is(err, tool.ErrOutputTooLarge) {
		t.Fatalf("%v", err)
	}
}

func TestRun_ReportsFailure(t *testing.T) {
	dir := t.TempDir()
	err := tool.Run(t.Context(), tool.Cmd{Path: script(t, `echo "cannot read $HOME/in" >&2; exit 3`), Dir: dir})
	var ee *tool.ExitError
	if !errors.As(err, &ee) || ee.Code != 3 || !strings.Contains(ee.Output, "cannot read") || strings.Contains(ee.Output, dir) {
		t.Fatalf("%v", err)
	}
	if err := tool.Run(t.Context(), tool.Cmd{Path: script(t, "kill -SEGV $$"), Dir: dir}); !errors.As(err, &ee) || ee.Signal == "" {
		t.Fatalf("%v", err)
	}
	if err := tool.Run(t.Context(), tool.Cmd{Path: "no-such-program-here", Dir: dir}); !errors.Is(err, tool.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}
