package tool_test

import (
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/blobs/tool"
)

func TestLimits_CPUTime(t *testing.T) {
	start := time.Now()
	err := tool.Run(t.Context(), tool.Cmd{Path: script(t, "while :; do :; done"), Dir: t.TempDir(), Limits: tool.Limits{CPU: time.Second, Timeout: 30 * time.Second}})
	if !errors.Is(err, tool.ErrTimeout) || time.Since(start) > 15*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

func TestLimits_FileSize(t *testing.T) {
	p := script(t, "sleep 0.2; exec dd if=/dev/zero of=big bs=64k count=100")
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Dir: t.TempDir(), Limits: tool.Limits{FileSize: 1 << 20}}); !errors.Is(err, tool.ErrOutputTooLarge) {
		t.Fatalf("%v", err)
	}
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Dir: t.TempDir()}); err != nil {
		t.Fatalf("without the limit: %v", err)
	}
}

func TestLimits_Memory(t *testing.T) {
	p := script(t, "sleep 0.2; exec dd if=/dev/zero of=/dev/null bs=300M count=1")
	var ee *tool.ExitError
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Dir: t.TempDir(), Limits: tool.Limits{Memory: 128 << 20}}); !errors.As(err, &ee) {
		t.Fatalf("%v", err)
	}
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Dir: t.TempDir()}); err != nil {
		t.Fatalf("without the limit: %v", err)
	}
}

// TOOL_TEST_ISOLATION=required makes a system that cannot isolate a failure.
func TestIsolate_HasNoNetwork(t *testing.T) {
	if err := tool.CanIsolate(t.Context()); err != nil {
		if os.Getenv("TOOL_TEST_ISOLATION") == "required" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	p := script(t, fmt.Sprintf("exec bash -c 'exec 3<>/dev/tcp/127.0.0.1/%d'", l.Addr().(*net.TCPAddr).Port))
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Dir: t.TempDir()}); err != nil {
		t.Fatalf("not isolated, it should connect: %v", err)
	}
	var ee *tool.ExitError
	if err := tool.Run(t.Context(), tool.Cmd{Path: p, Dir: t.TempDir(), Isolate: true}); !errors.As(err, &ee) {
		t.Fatalf("isolated, it connected: %v", err)
	}
}
