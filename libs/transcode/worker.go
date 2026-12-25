package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/awesome-goose/goose/modules/queues"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"

	"github.com/thescaffold/gox-packages/libs/blobs/images"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/tool"
	"github.com/thescaffold/gox-packages/libs/outbox"
)

// Limits bound what a worker accepts and spends on one job. Zero fields take
// the defaults given.
type Limits struct {
	// Source is the largest file accepted, by kind: 4 GiB of video, 1 GiB of
	// audio, 25 MiB of picture, 100 MiB of document.
	Source map[Kind]int64
	// Time is how long one try may take, by kind: 4 hours for a video, 1 hour
	// for audio, 10 minutes for the others.
	Time map[Kind]time.Duration
	// Output is the most one try may write to disk besides the source (8 GiB).
	Output int64
	// Duration is the longest recording (6 hours).
	Duration time.Duration
	// Pixels in one frame of video or one picture (40 million).
	Pixels int
	// Memory a tool may use, Linux only (0: no limit here; limit the container).
	Memory int64
}

// Tools are the programs a worker runs: names in PATH, or absolute paths.
type Tools struct {
	FFmpeg, FFprobe, Soffice, CWebP, AVIFEnc string
}

// Worker converts files.
type Worker struct {
	DB    *gorm.DB
	Store objectstore.ObjectStore

	// Kinds this worker takes; empty means all.
	Kinds []Kind
	// Concurrency is how many jobs of each kind run at once (1).
	Concurrency int
	// Threads each encoder may use (0: the tool decides).
	Threads int
	// TempDir holds a private folder per job (the system's own if empty). A
	// video needs room for the source and all its renditions.
	TempDir string
	// Isolate runs the tools that read untrusted files without a network
	// (tool.CanIsolate says whether the system allows it).
	Isolate bool
	Limits  Limits
	Tools   Tools
	// Images says which versions of a picture to make. MaxBytes and MaxPixels
	// follow Limits.
	Images images.Options
	// PollInterval is how often an idle worker looks for a job (2 seconds).
	PollInterval time.Duration
	Log          *slog.Logger

	// heartbeat is how often progress is written and a cancellation noticed.
	heartbeat time.Duration
}

func pick[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}

var (
	defaultSource = map[Kind]int64{KindVideo: 4 << 30, KindAudio: 1 << 30, KindImage: 25 << 20, KindDocument: 100 << 20}
	defaultTime   = map[Kind]time.Duration{KindVideo: 4 * time.Hour, KindAudio: time.Hour, KindImage: 10 * time.Minute, KindDocument: 10 * time.Minute}
)

func (w *Worker) maxSource(k Kind) int64       { return pick(w.Limits.Source[k], defaultSource[k]) }
func (w *Worker) maxTime(k Kind) time.Duration { return pick(w.Limits.Time[k], defaultTime[k]) }
func (w *Worker) maxOutput() int64             { return pick(w.Limits.Output, 8<<30) }
func (w *Worker) maxDuration() time.Duration   { return pick(w.Limits.Duration, 6*time.Hour) }
func (w *Worker) maxPixels() int               { return pick(w.Limits.Pixels, 40_000_000) }
func (w *Worker) log() *slog.Logger            { return pick(w.Log, slog.Default()) }

func (w *Worker) kinds() []Kind {
	if len(w.Kinds) == 0 {
		return Kinds()
	}
	return w.Kinds
}

// Handlers returns the queue handlers to register, one per kind:
//
//	for _, h := range worker.Handlers() { queue.Process(h) }
func (w *Worker) Handlers() []*queues.JobHandler {
	var out []*queues.JobHandler
	for _, k := range w.kinds() {
		// The worker keeps its own time and records why it stopped; the
		// queue's limit is a backstop beyond it.
		limit := w.maxTime(k) + 15*time.Minute
		out = append(out, queues.NewHandler(QueueName, string(k), w.handle).
			WithMinWorkers(1).WithMaxWorkers(max(w.Concurrency, 1)).
			WithPollInterval(int(pick(w.PollInterval, 2*time.Second)/time.Millisecond)).
			WithTimeout(int(limit/time.Millisecond)).WithExponentialBackoff())
	}
	return out
}

func (w *Worker) handle(ctx context.Context, q *queues.QueueJob) (any, error) {
	m, err := queues.GetJobData[message](q)
	if err != nil {
		return nil, err
	}
	return w.run(ctx, m.JobID, m.Round)
}

// errSuperseded ends a try whose job was cancelled or taken by another worker.
var errSuperseded = errors.New("transcode: the job was cancelled or taken over")

// Run does one try of a job. An error means the queue should bring the job
// back; a job that failed for good, was cancelled or is already done is not one.
func (w *Worker) Run(ctx context.Context, id string) (any, error) { return w.run(ctx, id, anyRound) }

// anyRound takes a job whatever its round.
const anyRound = -1

func (w *Worker) run(ctx context.Context, id string, round int) (any, error) {
	job, err := w.claim(ctx, id, round)
	if err != nil {
		return nil, err
	}
	if job == nil {
		w.tidy(ctx, id)
		return map[string]any{"skipped": true}, nil
	}
	log := w.log().With("job", job.ID, "workspace", job.WorkspaceID, "kind", job.Kind, "try", job.Tries)
	if job.Tries > MaxTries {
		// Every try before this one ended without a word: the worker died, most
		// likely of this file.
		w.sweep(ctx, job, job.Attempt)
		f := &failure{code: FailInternal, reason: "Converting the file stopped unexpectedly, more than once."}
		if err := w.fail(ctx, job, f, log); err != nil && !errors.Is(err, errSuperseded) {
			return nil, err
		}
		return map[string]any{"status": StatusFailed, "code": f.code}, nil
	}

	start := time.Now()
	res, err := w.attempt(ctx, job, log)
	// Recording the end and tidying up happen even when ctx is over.
	after, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer stop()
	if err == nil {
		if err = w.finish(after, job, res); err == nil {
			log.Info("transcode: done", "took", time.Since(start), "bytes", res.Bytes)
			w.sweep(after, job, job.Attempt) // earlier tries' leftovers
			return map[string]any{"status": StatusDone}, nil
		}
		if !errors.Is(err, errSuperseded) {
			return w.unsure(ctx, after, job, err, log)
		}
	}
	w.sweep(after, job, job.Attempt+1) // this try's too
	out, _, err := w.unfinished(ctx, after, job, err, log)
	return out, err
}

// unfinished records a try that did not make it: given back to the queue, or
// failed for good. settled is nil once the row says so, errSuperseded when the
// row is no longer this try's, and otherwise what kept it from being written.
func (w *Worker) unfinished(ctx, after context.Context, job *Job, cause error, log *slog.Logger) (out any, settled, err error) {
	switch {
	case errors.Is(cause, errSuperseded):
		log.Info("transcode: stopped", "reason", "cancelled or taken over")
		return map[string]any{"skipped": true}, errSuperseded, nil
	case errors.Is(ctx.Err(), context.Canceled):
		// The worker is shutting down. That is not the job's fault: give the try back.
		return nil, w.release(after, job, map[string]any{"tries": gorm.Expr("tries - 1")}), ctx.Err()
	}
	f := classify(cause)
	if f.retry && job.Tries < MaxTries {
		log.Warn("transcode: will try again", "error", cause)
		return nil, w.release(after, job, map[string]any{"failure_code": f.code, "failure_reason": f.reason}), f
	}
	settled = w.fail(after, job, f, log)
	if settled != nil && !errors.Is(settled, errSuperseded) {
		return nil, settled, settled // the queue brings it back, and the next try records it
	}
	return map[string]any{"status": StatusFailed, "code": f.code}, settled, nil
}

// unsure ends a try whose files are all uploaded but whose last transaction
// returned an error: a connection lost at the wrong moment does that to one that
// committed. The files are the job's result if it did, so nothing is deleted
// until the row says it did not. Writing to the row first also settles the
// matter: it waits for the transaction, should the database still be at it.
func (w *Worker) unsure(ctx, after context.Context, job *Job, cause error, log *slog.Logger) (any, error) {
	out, settled, err := w.unfinished(ctx, after, job, cause, log)
	if errors.Is(settled, errSuperseded) {
		var now Job
		if settled = w.DB.WithContext(after).Where("id = ?", job.ID).Limit(1).Find(&now).Error; settled == nil {
			if now.Status == StatusDone && now.Attempt == job.Attempt {
				log.Info("transcode: done", "error", cause)
				w.sweep(after, job, job.Attempt)
				return map[string]any{"status": StatusDone}, nil
			}
			out, err = map[string]any{"skipped": true}, nil
		}
	}
	if settled != nil {
		// Still unknown. The next try, or tidy, removes what turns out to be left over.
		log.Error("transcode: could not record the end of the job", "error", settled)
		return nil, cause
	}
	w.sweep(after, job, job.Attempt+1)
	return out, err
}

// claim marks the job running for this try, or returns nil when there is
// nothing to do (done, failed, cancelled, deleted, or queued again since by a
// message of its own).
func (w *Worker) claim(ctx context.Context, id string, round int) (*Job, error) {
	var job *Job
	err := w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		q := tx.Model(&Job{}).Where("id = ? AND status IN ?", id, []Status{StatusQueued, StatusRunning})
		if round != anyRound {
			q = q.Where("round = ?", round)
		}
		res := q.Updates(map[string]any{"status": StatusRunning, "attempt": gorm.Expr("attempt + 1"), "tries": gorm.Expr("tries + 1"),
			"progress": 0, "started_at": gorm.Expr("COALESCE(started_at, ?)", now), "updated_at": now})
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		job = &Job{}
		return tx.Where("id = ?", id).First(job).Error
	})
	return job, err
}

// tidy removes what a worker that died left of a job that has ended since.
func (w *Worker) tidy(ctx context.Context, id string) {
	var j Job
	if err := w.DB.WithContext(ctx).Where("id = ?", id).Limit(1).Find(&j).Error; err != nil {
		w.log().Warn("transcode: could not look at an ended job", "job", id, "error", err)
		return
	}
	switch j.Status {
	case StatusDone:
		w.sweep(ctx, &j, j.Attempt)
	case StatusFailed, StatusCancelled:
		w.sweep(ctx, &j, j.Attempt+1)
	}
}

// mine selects the job's row only while this try owns it.
func (w *Worker) mine(ctx context.Context, tx *gorm.DB, j *Job) *gorm.DB {
	return tx.WithContext(ctx).Model(&Job{}).Where("id = ? AND attempt = ? AND status = ?", j.ID, j.Attempt, StatusRunning)
}

// release gives the job back to the queue.
func (w *Worker) release(ctx context.Context, j *Job, also map[string]any) error {
	also["status"], also["progress"], also["updated_at"] = StatusQueued, 0, time.Now().UTC()
	res := w.mine(ctx, w.DB, j).Updates(also)
	if res.Error != nil {
		w.log().Error("transcode: could not release the job", "job", j.ID, "error", res.Error)
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errSuperseded
	}
	return nil
}

func (w *Worker) finish(ctx context.Context, j *Job, r Result) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return w.settle(ctx, j, EventCompleted, map[string]any{"status": StatusDone, "progress": 100, "result": json.RawMessage(b),
		"failure_code": "", "failure_reason": ""}, Event{Status: StatusDone})
}

// fail records that the job failed for good.
func (w *Worker) fail(ctx context.Context, j *Job, f *failure, log *slog.Logger) error {
	log.Warn("transcode: failed", "code", f.code, "error", f)
	return w.settle(ctx, j, EventFailed, map[string]any{"status": StatusFailed, "failure_code": f.code, "failure_reason": f.reason},
		Event{Status: StatusFailed, FailureCode: f.code, FailureReason: f.reason})
}

// settle writes the job's end and its event together.
func (w *Worker) settle(ctx context.Context, j *Job, name string, set map[string]any, e Event) error {
	return w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		set["finished_at"], set["updated_at"] = now, now
		res := w.mine(ctx, tx, j).Updates(set)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errSuperseded
		}
		e.JobID, e.WorkspaceID, e.Kind, e.Ref = j.ID, j.WorkspaceID, j.Kind, j.Ref
		_, err := outbox.Add(tx, name, e)
		return err
	})
}

// progress is what a conversion reports, from 0 to 1.
type progress struct{ v atomic.Int64 }

func (p *progress) set(part float64) {
	p.v.Store(int64(min(max(part, 0), 1) * 100))
}

// task is one conversion in its private folder: it reads in and leaves its
// results in out.
type task struct {
	w   *Worker
	job *Job
	dir string // everything
	in  string // the source: no extension, so no tool guesses from one
	out string
	p   *progress
}

// attempt fetches the source, converts it and uploads the results.
func (w *Worker) attempt(ctx context.Context, j *Job, log *slog.Logger) (Result, error) {
	st, err := objectstore.ForWorkspace(w.Store, j.WorkspaceID)
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, w.maxTime(j.Kind))
	defer cancel()
	ctx, supersede := context.WithCancelCause(ctx)
	defer supersede(nil)

	var p progress
	beat := make(chan struct{})
	go func() {
		defer close(beat)
		t := time.NewTicker(pick(w.heartbeat, 2*time.Second))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				res := w.mine(ctx, w.DB, j).Updates(map[string]any{"progress": min(p.v.Load(), 99), "updated_at": time.Now().UTC()})
				if res.Error != nil {
					if ctx.Err() == nil {
						log.Warn("transcode: could not record progress", "error", res.Error)
					}
				} else if res.RowsAffected == 0 {
					supersede(errSuperseded)
					return
				}
			}
		}
	}()
	defer func() { supersede(nil); <-beat }()

	r, err := w.convert(ctx, st, j, &p)
	if err != nil && errors.Is(context.Cause(ctx), errSuperseded) {
		return Result{}, errSuperseded
	}
	return r, err
}

func (w *Worker) convert(ctx context.Context, st objectstore.ObjectStore, j *Job, p *progress) (Result, error) {
	w.sweep(ctx, j, j.Attempt)
	// A worker killed a moment ago may have left as much as this job needs.
	if err := w.ClearTemp(); err != nil {
		w.log().Warn("transcode: could not clear the temporary folder", "error", err)
	}
	dir, done, err := workdir(w.TempDir)
	if err != nil {
		return Result{}, err
	}
	defer done()
	t := &task{w: w, job: j, dir: dir, in: filepath.Join(dir, "in"), out: filepath.Join(dir, "out"), p: p}
	if err := os.Mkdir(t.out, 0o700); err != nil {
		return Result{}, err
	}
	if err := w.fetch(ctx, st, j, t.in); err != nil {
		return Result{}, err
	}
	var r Result
	switch j.Kind {
	case KindVideo:
		r, err = t.video(ctx)
	case KindAudio:
		r, err = t.audio(ctx)
	case KindImage:
		r, err = t.image(ctx)
	case KindDocument:
		r, err = t.document(ctx)
	default:
		err = fail(FailUnsupported, "This kind of file is not supported.", nil)
	}
	if err != nil {
		return Result{}, err
	}
	return r, t.upload(ctx, st, &r)
}

func (w *Worker) fetch(ctx context.Context, st objectstore.ObjectStore, j *Job, to string) error {
	limit := w.maxSource(j.Kind)
	tooLarge := fail(FailTooLarge, "The file is larger than the "+size(limit)+" allowed.", nil)
	rc, info, err := st.Get(ctx, j.SourceKey, nil)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	if info.Size > limit {
		return tooLarge
	}
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(rc, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > limit {
		return tooLarge
	}
	if n == 0 {
		return fail(FailDamaged, "The file is empty.", nil)
	}
	return nil
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return strconv.FormatFloat(float64(n)/(1<<30), 'g', 3, 64) + " GB"
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'g', 3, 64) + " MB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// folder is where a try writes.
func folder(j *Job, attempt int) string { return j.Root() + "/" + strconv.Itoa(attempt) }

// key is the object key of a file in out, given relative to it.
func (t *task) key(rel string) string { return folder(t.job, t.job.Attempt) + "/" + rel }

var mediaTypes = map[string]string{
	".m3u8": "application/vnd.apple.mpegurl", ".m4s": "video/iso.segment", ".mp4": "video/mp4", ".m4a": "audio/mp4",
	".webm": "audio/webm", ".webp": "image/webp", ".avif": "image/avif", ".jpeg": "image/jpeg", ".pdf": "application/pdf",
}

// upload sends everything in out. Playlists go last, so none names a segment
// that is not there yet.
func (t *task) upload(ctx context.Context, st objectstore.ObjectStore, r *Result) error {
	var media, lists []string
	var total int64
	err := filepath.WalkDir(t.out, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("transcode: unexpected %s in the output", d.Type())
		}
		rel, err := filepath.Rel(t.out, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if total += info.Size(); total > t.w.maxOutput() {
			return tool.ErrOutputTooLarge
		}
		if filepath.Ext(rel) == ".m3u8" {
			lists = append(lists, filepath.ToSlash(rel))
		} else {
			media = append(media, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, batch := range [][]string{media, lists} {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(4)
		for _, rel := range batch {
			g.Go(func() error {
				f, err := os.Open(filepath.Join(t.out, filepath.FromSlash(rel)))
				if err != nil {
					return err
				}
				defer func() { _ = f.Close() }()
				mt := mediaTypes[filepath.Ext(rel)]
				if mt == "" {
					return fmt.Errorf("transcode: unexpected file %s in the output", rel)
				}
				_, err = st.Put(gctx, t.key(rel), f, objectstore.PutOptions{MediaType: mt})
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}
	r.Prefix, r.Bytes = folder(t.job, t.job.Attempt), total
	return nil
}

// sweep removes what tries before the given one wrote. It is best effort: the
// next try, or RemoveOutputs, gets what it misses.
func (w *Worker) sweep(ctx context.Context, j *Job, before int) {
	err := remove(ctx, w.Store, j, func(attempt int) bool { return attempt < before })
	if err != nil && ctx.Err() == nil {
		w.log().Warn("transcode: could not remove an old try's files", "job", j.ID, "error", err)
	}
}

// RemoveOutputs deletes everything a job wrote, for when its resource is
// deleted. The source is the caller's to delete. Cancel a running job first.
func RemoveOutputs(ctx context.Context, store objectstore.ObjectStore, j *Job) error {
	return remove(ctx, store, j, func(int) bool { return true })
}

func remove(ctx context.Context, store objectstore.ObjectStore, j *Job, which func(attempt int) bool) error {
	st, err := objectstore.ForWorkspace(store, j.WorkspaceID)
	if err != nil {
		return err
	}
	root := j.Root() + "/"
	for after := ""; ; {
		page, err := st.List(ctx, root, objectstore.ListOptions{After: after})
		if err != nil {
			return err
		}
		for _, o := range page.Objects {
			name, _, _ := strings.Cut(strings.TrimPrefix(o.Key, root), "/")
			if n, err := strconv.Atoi(name); err != nil || !which(n) {
				continue
			}
			if err := st.Delete(ctx, o.Key); err != nil {
				return err
			}
		}
		if after = page.Next; after == "" {
			return nil
		}
	}
}
