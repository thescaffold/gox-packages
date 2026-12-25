package transcode

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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
	b.wantFailed(b.run(j), FailInternal)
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
