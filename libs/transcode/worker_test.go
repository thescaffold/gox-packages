package transcode

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awesome-goose/goose/modules/queues"
	"gorm.io/gorm"
)

var rtf = []byte(`{\rtf1 hello}`)

func (b *bench) queued() (n int64) {
	b.DB.Model(&queues.QueueJob{}).Where("status = 'new'").Count(&n)
	return n
}

func TestSubmit_StaysInTheWorkspace(t *testing.T) {
	db := testDB(t)
	ok := Request{ID: "j1", WorkspaceID: "a", Kind: KindVideo, SourceKey: "ws/a/up/x", OutputPrefix: "ws/a/media/"}
	for name, change := range map[string]func(*Request){
		"another workspace's source":  func(r *Request) { r.SourceKey = "ws/b/up/x" },
		"another workspace's output":  func(r *Request) { r.OutputPrefix = "ws/b/media" },
		"a workspace whose name fits": func(r *Request) { r.SourceKey = "ws/ab/up/x" },
		"climbing out":                func(r *Request) { r.SourceKey = "ws/a/../b/x" },
		"output climbing out":         func(r *Request) { r.OutputPrefix = "ws/a/../b" },
		"no workspace":                func(r *Request) { r.WorkspaceID = "" },
		"a workspace with a slash":    func(r *Request) { r.WorkspaceID = "a/b" },
		"an unknown kind":             func(r *Request) { r.Kind = "exe" },
		"a path as ID":                func(r *Request) { r.ID = "../x" },
		"its own output as source":    func(r *Request) { r.SourceKey = "ws/a/media/j1/1/x" },
		"the workspace itself":        func(r *Request) { r.OutputPrefix = "ws/a/" },
	} {
		r := ok
		change(&r)
		if _, err := Submit(db, r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Submit(db, ok); err != nil {
		t.Fatal(err)
	}
	// Again: the same job, queued once.
	again, err := Submit(db, ok)
	if err != nil || again.ID != "j1" {
		t.Fatal(again, err)
	}
	var n int64
	if db.Model(&queues.QueueJob{}).Count(&n); n != 1 {
		t.Fatalf("queued %d times", n)
	}
	// The same ID from another workspace tells it nothing and changes nothing.
	other := Request{ID: "j1", WorkspaceID: "b", Kind: KindVideo, SourceKey: "ws/b/up/x", OutputPrefix: "ws/b/media"}
	if j, err := Submit(db, other); !errors.Is(err, ErrInvalid) || j != nil {
		t.Fatal(j, err)
	}
	for what, err := range map[string]error{"cancel": Cancel(db, "b", "j1"), "retry": Retry(db, "b", "j1")} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s from another workspace: %v", what, err)
		}
	}
	// A transaction that rolls back leaves neither a job nor a message.
	boom := errors.New("boom")
	ok.ID = "j2"
	if err := db.Transaction(func(tx *gorm.DB) error {
		if _, err := Submit(tx, ok); err != nil {
			return err
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := Get(db, "a", "j2"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if db.Model(&queues.QueueJob{}).Count(&n); n != 1 {
		t.Fatalf("%d messages", n)
	}
}

func TestRun_TriesAgainAfterStorageTroubleThenGivesUp(t *testing.T) {
	b := newBench(t)
	good := b.Store
	b.Tools.Soffice, _ = fakeOffice(t)
	j := b.submit(KindDocument, rtf)
	b.Store = brokenStore{good}
	for try := 1; try < MaxTries; try++ {
		if _, err := b.Run(t.Context(), j.ID); err == nil {
			t.Fatal("the queue was told it went well")
		}
		if got := b.reload(j); got.Status != StatusQueued || got.Tries != try || got.FailureCode != FailInternal || strings.Contains(got.FailureReason, "connection reset") {
			t.Fatalf("%+v", got)
		}
	}
	if len(b.events()) != 0 {
		t.Fatal("an event before the end")
	}
	b.wantFailed(b.run(j), FailInternal)

	// An operator retries it once storage is back.
	b.Store = good
	if err := Retry(b.DB, "a", j.ID); err != nil {
		t.Fatal(err)
	}
	got := b.work(j)
	if got.Status != StatusDone || got.Tries != 1 || got.FailureCode != "" {
		t.Fatalf("%+v", got)
	}
	// Done is done: a message delivered twice changes nothing.
	before := b.written(j)
	if again := b.run(j); again.Attempt != got.Attempt || fmt.Sprint(b.written(j)) != fmt.Sprint(before) {
		t.Fatalf("%+v", again)
	}
	if err := Retry(b.DB, "a", j.ID); !errors.Is(err, ErrState) {
		t.Fatal(err)
	}
	if err := RemoveOutputs(t.Context(), b.Store, got); err != nil || len(b.written(j)) != 0 {
		t.Fatal(err, b.written(j))
	}
	if string(b.get("ws/a/up/source")) != string(rtf) {
		t.Fatal("the source went too")
	}
}

func TestRun_AfterAWorkerDied(t *testing.T) {
	b := newBench(t)
	b.Tools.Soffice, _ = fakeOffice(t)
	j := b.submit(KindDocument, rtf)
	// Two workers claimed it and died, the second while uploading.
	b.DB.Model(j).Updates(map[string]any{"status": StatusRunning, "attempt": 2, "tries": 2})
	b.put(j.Root()+"/2/half.pdf", []byte("x"))
	got := b.run(j)
	if got.Status != StatusDone || fmt.Sprint(b.written(j)) != "[3/document.pdf]" {
		t.Fatalf("%+v %v", got, b.written(j))
	}
	// A file that kills every worker must not go round for ever.
	j = b.submit(KindDocument, rtf)
	b.DB.Model(j).Updates(map[string]any{"status": StatusRunning, "attempt": MaxTries, "tries": MaxTries})
	b.put(j.Root()+"/3/half.pdf", []byte("x"))
	b.wantFailed(b.run(j), FailInternal) // and nothing left in the bucket

	// Cancelled when its worker was already dead: the queue's next delivery tidies up.
	j = b.submit(KindDocument, rtf)
	b.DB.Model(j).Updates(map[string]any{"status": StatusRunning, "attempt": 1, "tries": 1})
	b.put(j.Root()+"/1/half.pdf", []byte("x"))
	if err := Cancel(b.DB, "a", j.ID); err != nil {
		t.Fatal(err)
	}
	if got := b.run(j); got.Status != StatusCancelled || len(b.written(j)) != 0 {
		t.Fatalf("%+v %v", got, b.written(j))
	}
}

// lossy is a database that loses the answer to the commit that ends a job: it
// is done (or, with undone, is not) and then the connection drops. With dead
// nothing gets through after that.
type lossy struct {
	*sql.DB
	undone, dead bool
	lost         atomic.Bool
}

type lossyTx struct {
	*sql.Tx
	l    *lossy
	ends bool // it has written the event
}

func (l *lossy) BeginTx(ctx context.Context, o *sql.TxOptions) (gorm.ConnPool, error) {
	if l.dead && l.lost.Load() {
		return nil, errReset
	}
	tx, err := l.DB.BeginTx(ctx, o)
	return &lossyTx{Tx: tx, l: l}, err
}

var errReset = errors.New("connection reset by peer")

func (t *lossyTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	t.ends = t.ends || strings.Contains(q, `INSERT INTO "EventOutbox"`)
	return t.Tx.QueryContext(ctx, q, args...)
}

func (t *lossyTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	t.ends = t.ends || strings.Contains(q, `INSERT INTO "EventOutbox"`)
	return t.Tx.ExecContext(ctx, q, args...)
}

func (t *lossyTx) Commit() error {
	if !t.ends || !t.l.lost.CompareAndSwap(false, true) {
		return t.Tx.Commit()
	}
	end := t.Tx.Commit
	if t.l.undone {
		end = t.Tx.Rollback
	}
	return errors.Join(end(), errReset)
}

// runLossy does one try with such a database.
func (b *bench) runLossy(j *Job, l *lossy) error {
	b.t.Helper()
	good := b.Worker.DB
	defer func() { b.Worker.DB = good }()
	var err error
	if l.DB, err = good.DB(); err != nil {
		b.t.Fatal(err)
	}
	db := good.Session(&gorm.Session{NewDB: true, Context: b.t.Context()})
	db.Statement.ConnPool = l
	b.Worker.DB = db
	_, err = b.Run(b.t.Context(), j.ID)
	if !l.lost.Load() {
		b.t.Fatal("no answer was lost")
	}
	return err
}

func TestRun_KeepsTheFilesWhenTheLastAnswerIsLost(t *testing.T) {
	b := newBench(t)
	b.Tools.Soffice, _ = fakeOffice(t)
	want := func(j *Job, s Status, files string) {
		t.Helper()
		if got := b.reload(j); got.Status != s || fmt.Sprint(b.written(j)) != files {
			t.Fatalf("%+v %v, want %s %s", got, b.written(j), s, files)
		}
	}
	for tries := range MaxTries { // the last one has nobody after it
		j := b.submit(KindDocument, rtf)
		b.DB.Model(j).Update("tries", tries)
		if err := b.runLossy(j, &lossy{}); err != nil {
			t.Fatal(err)
		}
		want(j, StatusDone, "[1/document.pdf]")
	}
	if ev := b.events(); fmt.Sprint(ev) != "[transcode.completed transcode.completed transcode.completed]" {
		t.Fatal(ev)
	}

	// It did not commit after all: the try failed and leaves nothing.
	j := b.submit(KindDocument, rtf)
	if err := b.runLossy(j, &lossy{undone: true}); err == nil {
		t.Fatal("the queue was told it went well")
	}
	want(j, StatusQueued, "[]")

	// The database stays away, so nobody can say. Nothing is deleted until it is back.
	if err := b.runLossy(j, &lossy{undone: true, dead: true}); err == nil {
		t.Fatal("the queue was told it went well")
	}
	want(j, StatusRunning, "[2/document.pdf]")
	b.run(j)
	want(j, StatusDone, "[3/document.pdf]")
	j = b.submit(KindDocument, rtf)
	if err := b.runLossy(j, &lossy{dead: true}); err == nil {
		t.Fatal("the queue was told it went well")
	}
	want(j, StatusDone, "[1/document.pdf]")
	b.run(j)
	want(j, StatusDone, "[1/document.pdf]")
}

// Each cancel and retry leaves a message behind. None of them may take the job
// from the worker that has it, or use up its tries.
func TestQueue_OneMessagePerRoundCounts(t *testing.T) {
	b := newBench(t)
	office, _ := fakeOffice(t)
	b.Tools.Soffice = program(t, "sleep 1; exec "+office+` "$@"`)
	b.Concurrency = 5
	j := b.submit(KindDocument, rtf)
	for range 4 {
		if err := errors.Join(Cancel(b.DB, "a", j.ID), Retry(b.DB, "a", j.ID)); err != nil {
			t.Fatal(err)
		}
	}
	if b.queued() != 5 {
		t.Fatalf("%d messages", b.queued())
	}
	if got := b.work(j); got.Status != StatusDone || got.Tries != 1 || got.Attempt != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestClearTemp_KnowsWhatIsInUse(t *testing.T) {
	tmp := t.TempDir()
	w := &Worker{TempDir: tmp}
	used, done, err := workdir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	for name, old := range map[string]bool{"transcode-job-left": false, "transcode-new-now": false, "transcode-new-old": true, "transcode-mine": true, "other": true} {
		p := filepath.Join(tmp, name)
		if err := os.MkdirAll(filepath.Join(p, "out"), 0o700); err != nil {
			t.Fatal(err)
		}
		if old {
			_ = os.Chtimes(p, past, past)
		}
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(tmp, "transcode-job-link")); err != nil {
		t.Fatal(err)
	}
	if err := w.ClearTemp(); err != nil {
		t.Fatal(err)
	}
	names := func() (out []string) {
		left, _ := os.ReadDir(tmp)
		for _, e := range left {
			out = append(out, e.Name())
		}
		return out
	}
	// what a worker just killed left is gone; what is in use, and what is not ours, is not
	want := []string{"other", filepath.Base(used), "transcode-job-link", "transcode-mine", "transcode-new-now"}
	slices.Sort(want)
	if got := names(); !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	if done(); slices.Contains(names(), filepath.Base(used)) {
		t.Fatal("not removed")
	}
}

// A worker killed while converting: its folder goes before the next job starts,
// however soon that is.
func TestRun_ClearsAKilledWorkersFolder(t *testing.T) {
	b := newBench(t) // checks that nothing is left at the end
	b.Tools.Soffice, _ = fakeOffice(t)
	if err := os.MkdirAll(filepath.Join(b.TempDir, "transcode-job-1", "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := b.run(b.submit(KindDocument, rtf)); got.Status != StatusDone {
		t.Fatalf("%+v", got)
	}
}

func (b *bench) runWhile(j *Job, during func(cancel context.CancelFunc)) error {
	b.t.Helper()
	ctx, cancel := context.WithCancel(b.t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := b.Run(ctx, j.ID); done <- err }()
	for end := time.Now().Add(10 * time.Second); b.reload(j).Progress == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			b.t.Fatal("never got going")
		}
	}
	during(cancel)
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		b.t.Fatal("did not stop")
		return nil
	}
}

func TestRun_StopsWhenCancelledTakenOverOrShutDown(t *testing.T) {
	b := newBench(t)
	b.Tools.Soffice = program(t, "echo x > out/in.pdf; sleep 30")

	j := b.submit(KindDocument, rtf)
	if err := b.runWhile(j, func(context.CancelFunc) {
		if err := Cancel(b.DB, "a", j.ID); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got := b.reload(j); got.Status != StatusCancelled || len(b.written(j)) != 0 || len(b.events()) != 0 {
		t.Fatalf("%+v", got)
	}

	// Another worker took the job (this one was thought dead): its row is left alone.
	j = b.submit(KindDocument, rtf)
	if err := b.runWhile(j, func(context.CancelFunc) {
		b.DB.Model(&Job{}).Where("id = ?", j.ID).Updates(map[string]any{"attempt": 2, "tries": 2})
		b.put(j.Root()+"/2/theirs.pdf", []byte("x"))
	}); err != nil {
		t.Fatal(err)
	}
	if got := b.reload(j); got.Status != StatusRunning || got.Attempt != 2 || fmt.Sprint(b.written(j)) != "[2/theirs.pdf]" {
		t.Fatalf("%+v %v", got, b.written(j))
	}

	// Shutting down gives the try back.
	j = b.submit(KindDocument, rtf)
	if err := b.runWhile(j, func(stop context.CancelFunc) { stop() }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got := b.reload(j); got.Status != StatusQueued || got.Tries != 0 || got.Attempt != 1 || got.FinishedAt != nil {
		t.Fatalf("%+v", got)
	}
}

func TestQueue_RetriesByItself(t *testing.T) {
	b := newBench(t)
	// Killed once, as a machine short of memory does it, then well.
	office, _ := fakeOffice(t)
	mark := filepath.Join(t.TempDir(), "once")
	b.Tools.Soffice = program(t, `if [ ! -e `+mark+` ]; then touch `+mark+`; kill -9 $$; fi; exec `+office+` "$@"`)
	j := b.submit(KindDocument, rtf)
	b.DB.Model(&queues.QueueJob{}).Where("1 = 1").Update("retry_delay", 100)
	if got := b.work(j); got.Status != StatusDone || got.Tries != 2 {
		t.Fatalf("%+v", got)
	}
	if b.queued() != 0 {
		t.Fatal("a message is left")
	}
}
