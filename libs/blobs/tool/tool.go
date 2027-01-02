// Package tool runs an external program (an encoder, a converter) on a file
// nobody has vouched for.
//
// There is no shell: a program gets an argument vector, and Run refuses a flag
// the caller did not list, a path outside the job's own directory (absolute, or
// climbing out with "..") and an address ("http://host/x", "concat:/x"), so a
// mistake in building the arguments cannot become an option an attacker chose.
// It is a safety net, not knowledge of every program: an argument with a syntax
// of its own (a filter graph, "@list", a value given to a listed flag as
// "--flag=value") can name files in ways Run does not see. Never build one from
// text a stranger wrote.
// The program sees none of the host's environment (which holds its secrets),
// runs in its own process group so that everything it started dies with it, and
// is stopped when it runs too long or writes too much. On Linux it also gets
// kernel limits on CPU time, memory and file size, and with Isolate no network.
package tool

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrTimeout: the program ran longer than Limits allow (wall clock or CPU).
	ErrTimeout = errors.New("tool: took too long")
	// ErrOutputTooLarge: it wrote more than Limits allow.
	ErrOutputTooLarge = errors.New("tool: wrote too much")
	// ErrNotFound: the program is not installed.
	ErrNotFound = errors.New("tool: program not found")
	// ErrIsolation: Isolate was asked for and this system cannot do it.
	ErrIsolation = errors.New("tool: network isolation is not available here")
	// ErrArgument: an argument Run will not pass on.
	ErrArgument = errors.New("tool: argument refused")
)

// ExitError is a program that failed by itself.
type ExitError struct {
	Tool   string
	Code   int    // -1 when a signal ended it
	Signal string // set when a signal ended it (out of memory, a crash)
	Output string // the end of what it wrote to standard error
}

func (e *ExitError) Error() string {
	how := fmt.Sprintf("exit status %d", e.Code)
	if e.Signal != "" {
		how = e.Signal
	}
	if e.Output == "" {
		return fmt.Sprintf("tool: %s: %s", e.Tool, how)
	}
	return fmt.Sprintf("tool: %s: %s: %s", e.Tool, how, e.Output)
}

// Limits bound one run. Zero means no limit, except Timeout (10 minutes).
type Limits struct {
	Timeout time.Duration
	// DirSize caps everything in Dir, input included. It is checked twice a
	// second, so a fast writer can overshoot by what it writes in between.
	DirSize int64

	// Kernel limits, Linux only.
	CPU      time.Duration
	Memory   int64 // address space
	FileSize int64 // any one file
}

// Cmd is one run of a program.
type Cmd struct {
	// Path is the program: a name looked up in PATH, or an absolute path.
	Path string
	Args []string
	// Flags lists every argument beginning with "-" that may appear in Args,
	// exactly as written. Anything else beginning with "-" is refused.
	Flags []string
	// Dir is the job's private directory: the working directory, HOME and
	// TMPDIR. Paths in Args must lie in it.
	Dir string
	// Env adds to the minimal environment ("NAME=value").
	Env    []string
	Limits Limits
	// OnLine receives each line of standard output.
	OnLine func(string)
	// Isolate runs the program with no network at all (Linux, where the system
	// lets an ordinary user make a namespace; see CanIsolate).
	Isolate bool
}

const (
	defaultTimeout = 10 * time.Minute
	keepOutput     = 2 << 10
)

func (c Cmd) check() error {
	if !filepath.IsAbs(c.Dir) {
		return fmt.Errorf("%w: Dir must be an absolute path", ErrArgument)
	}
	allowed := make(map[string]bool, len(c.Flags))
	for _, f := range c.Flags {
		allowed[f] = true
	}
	dir := filepath.Clean(c.Dir)
	for _, a := range c.Args {
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("%w: contains NUL", ErrArgument)
		}
		if strings.HasPrefix(a, "-") {
			if !allowed[a] {
				return fmt.Errorf("%w: flag %q is not on the list", ErrArgument, a)
			}
			continue
		}
		p := strings.TrimPrefix(a, "file:")
		if climbs(p) {
			return fmt.Errorf("%w: a path with \"..\" in it", ErrArgument)
		}
		if filepath.IsAbs(p) {
			if p = filepath.Clean(p); p != dir && !strings.HasPrefix(p, dir+string(filepath.Separator)) {
				return fmt.Errorf("%w: a path outside the job's directory", ErrArgument)
			}
		} else if strings.Contains(p, ":/") || strings.Contains(p, `:\`) {
			return fmt.Errorf("%w: an address, or a path behind a prefix", ErrArgument)
		}
	}
	return nil
}

// climbs reports a ".." segment, also behind a prefix ("x:../y").
func climbs(p string) bool {
	return slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return strings.ContainsRune(`/\:=,|`, r) }), "..")
}

// Run runs the program to its end. When ctx ends first the program is killed and
// Run returns ctx's error.
func Run(ctx context.Context, c Cmd) error {
	if err := c.check(); err != nil {
		return err
	}
	path, err := exec.LookPath(c.Path)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrNotFound, c.Path)
	}
	if path, err = filepath.Abs(path); err != nil {
		return err
	}
	timeout := c.Limits.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, path, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + c.Dir, "TMPDIR=" + c.Dir, "LANG=C.UTF-8"}, c.Env...)
	if err := prepare(cmd, c.Isolate); err != nil {
		return err
	}
	cmd.Cancel = func() error { return killGroup(cmd) }
	// A grandchild may hold the pipes open after the program is gone.
	cmd.WaitDelay = 5 * time.Second
	tail := &tailWriter{max: keepOutput}
	cmd.Stderr = tail
	var lines *lineWriter
	if c.OnLine != nil {
		lines = &lineWriter{fn: c.OnLine}
		cmd.Stdout = lines
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("tool: start %s: %w", filepath.Base(path), err)
	}
	if err := limit(cmd.Process.Pid, c.Limits); err != nil {
		_ = killGroup(cmd)
		_ = cmd.Wait()
		return fmt.Errorf("tool: limit %s: %w", filepath.Base(path), err)
	}

	var tooLarge atomic.Bool
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		if c.Limits.DirSize <= 0 {
			return
		}
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
				if dirSize(c.Dir) > c.Limits.DirSize {
					tooLarge.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	err = cmd.Wait()
	// Take the measure before cancel: after it runCtx says nothing.
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	cancel()
	<-watched
	_ = killGroup(cmd) // whatever it left running
	if lines != nil {
		lines.flush()
	}

	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case tooLarge.Load(), c.Limits.DirSize > 0 && dirSize(c.Dir) > c.Limits.DirSize:
		return ErrOutputTooLarge
	case err == nil:
		return nil
	case timedOut:
		return ErrTimeout
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return fmt.Errorf("tool: %s: %w", filepath.Base(path), err)
	}
	sig := signalOf(ee)
	switch sig {
	case sigCPU:
		return ErrTimeout
	case sigFileSize:
		return ErrOutputTooLarge
	}
	out := strings.ReplaceAll(strings.TrimSpace(tail.String()), filepath.Clean(c.Dir), "")
	return &ExitError{Tool: filepath.Base(path), Code: ee.ExitCode(), Signal: sig, Output: strings.ToValidUTF8(out, "?")}
}

// dirSize adds up the files under dir, ignoring what disappears meanwhile.
func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if i, err := d.Info(); err == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return n
}

// tailWriter keeps the last max bytes.
type tailWriter struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailWriter) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.b) }

// lineWriter calls fn per line; a line longer than 64 KiB is dropped.
type lineWriter struct {
	fn  func(string)
	buf []byte
}

const maxLine = 64 << 10

func (l *lineWriter) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		adv, line, _ := bufio.ScanLines(l.buf, false)
		if adv == 0 {
			break
		}
		l.fn(string(line))
		l.buf = l.buf[adv:]
	}
	if len(l.buf) > maxLine {
		l.buf = nil
	}
	return len(p), nil
}

func (l *lineWriter) flush() {
	if len(l.buf) > 0 {
		l.fn(string(l.buf))
	}
	l.buf = nil
}

var _ io.Writer = (*lineWriter)(nil)
