// Package transcode turns uploaded media and documents into what a browser can
// play or show: a video into an HLS ladder with an audio-only rendition, audio
// into AAC and Opus, a picture into WebP and AVIF at several widths, an Office
// document into PDF.
//
// An app submits a job in the transaction that records the upload:
//
//	job, err := transcode.Submit(tx, transcode.Request{
//		WorkspaceID: ws, Kind: transcode.KindVideo,
//		SourceKey: "ws/" + ws + "/uploads/lecture", OutputPrefix: "ws/" + ws + "/media", Ref: resourceID,
//	})
//
// A Worker, normally in a container of its own (cmd/transcode-worker), takes
// the job from the goose queue, writes the results to the object store and
// records progress, the result or the reason it failed on the job's row. In the
// same transaction it adds an outbox event, "transcode.completed" or
// "transcode.failed".
//
// Everything a worker reads and writes for a job goes through
// objectstore.ForWorkspace, so a job can touch only its own workspace's objects.
package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/awesome-goose/goose/modules/queues"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/thescaffold/gox-packages/libs/blobs/images"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
)

// Kind is what a job makes. The file must be of that kind: its contents are
// checked, its name and media type are not.
type Kind string

const (
	KindVideo    Kind = "video"    // HLS: 144p, 240p, 360p, 720p as the source allows, and audio alone
	KindAudio    Kind = "audio"    // AAC (.m4a) and Opus (.webm)
	KindImage    Kind = "image"    // WebP and AVIF at several widths, and a thumbnail
	KindDocument Kind = "document" // Word, Excel, PowerPoint, OpenDocument, RTF to PDF
)

// Kinds lists every kind.
func Kinds() []Kind { return []Kind{KindVideo, KindAudio, KindImage, KindDocument} }

func (k Kind) valid() bool {
	switch k {
	case KindVideo, KindAudio, KindImage, KindDocument:
		return true
	}
	return false
}

// Status of a job.
type Status string

const (
	StatusQueued    Status = "queued" // also between tries
	StatusRunning   Status = "running"
	StatusDone      Status = "done"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
)

// QueueName is the goose queue jobs wait in; the job name is the kind, so
// pictures do not wait behind a long video.
const QueueName = "transcode"

// MaxTries is how often a job is tried before it fails for good. A file that
// cannot be converted fails at once; tries are for storage and database
// trouble, and for a worker that dies.
const MaxTries = 3

var (
	// ErrNotFound: no such job in that workspace.
	ErrNotFound = errors.New("transcode: job not found")
	// ErrInvalid: a request that can never work.
	ErrInvalid = errors.New("transcode: invalid request")
	// ErrState: the job is not in a state that allows this.
	ErrState = errors.New("transcode: not possible in the job's current state")
)

// Request asks for one conversion.
type Request struct {
	// ID makes Submit idempotent: submitting an ID again returns the first
	// job. Empty makes a new one. Letters, digits, "-" and "_", at most 36.
	ID          string
	WorkspaceID string
	Kind        Kind
	// SourceKey is the object to convert, inside ws/<WorkspaceID>/.
	SourceKey string
	// OutputPrefix is where results go, inside ws/<WorkspaceID>/. A job writes
	// only under <OutputPrefix>/<job ID>/, so many jobs can share a prefix.
	OutputPrefix string
	// Ref is the caller's own reference (a resource's ID), returned with the
	// job and its event.
	Ref string
}

// Job is the record of one conversion.
type Job struct {
	ID           string `gorm:"primaryKey;type:varchar(36)" json:"id"`
	WorkspaceID  string `gorm:"type:varchar(255);not null;index" json:"workspaceId"`
	Kind         Kind   `gorm:"type:varchar(16);not null" json:"kind"`
	SourceKey    string `gorm:"type:varchar(1024);not null" json:"sourceKey"`
	OutputPrefix string `gorm:"type:varchar(1024);not null" json:"outputPrefix"`
	Ref          string `gorm:"type:varchar(255);not null;default:''" json:"ref,omitempty"`
	Status       Status `gorm:"type:varchar(16);not null;index" json:"status"`
	// Progress is 0 to 100.
	Progress int `gorm:"not null;default:0" json:"progress"`
	// Tries counts towards MaxTries. Attempt only ever grows: it names the
	// folder a try writes to and tells a worker that another has taken over.
	Tries   int `gorm:"not null;default:0" json:"tries"`
	Attempt int `gorm:"not null;default:0" json:"-"`
	// Round grows with each Retry. A queue message carries the round it was
	// sent in, and one from an earlier round is ignored: only one message can
	// ever start the job.
	Round int `gorm:"not null;default:0" json:"-"`
	// FailureCode and FailureReason say why the last try failed, in words fit
	// for the person who uploaded the file.
	FailureCode   string          `gorm:"type:varchar(32);not null;default:''" json:"failureCode,omitempty"`
	FailureReason string          `gorm:"type:text;not null;default:''" json:"failureReason,omitempty"`
	Result        json.RawMessage `gorm:"type:jsonb" json:"result,omitempty"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
	StartedAt     *time.Time      `json:"startedAt,omitempty"`
	FinishedAt    *time.Time      `json:"finishedAt,omitempty"`
}

func (Job) TableName() string { return "TranscodeJobs" }

// Root is the folder that holds everything the job writes.
func (j Job) Root() string { return strings.TrimSuffix(j.OutputPrefix, "/") + "/" + j.ID }

// Results decodes a finished job's Result.
func (j Job) Results() (Result, error) {
	var r Result
	if len(j.Result) == 0 {
		return r, fmt.Errorf("%w: it has no result", ErrState)
	}
	err := json.Unmarshal(j.Result, &r)
	return r, err
}

// Result says what a job made. Keys are object store keys.
type Result struct {
	// Prefix is the folder of this result; every object in it belongs to it.
	Prefix string `json:"prefix"`
	// Bytes is the size of everything in it.
	Bytes int64 `json:"bytes"`
	// Duration of a video or sound, in seconds.
	Duration float64 `json:"duration,omitempty"`
	// Width and Height of the original picture or video, the right way up.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`

	// Playlist is a video's HLS master playlist.
	Playlist string `json:"playlist,omitempty"`
	// Renditions of a video, smallest first, audio alone last; or the files of a sound.
	Renditions []Rendition `json:"renditions,omitempty"`
	// Images are a picture's versions.
	Images *images.Set `json:"images,omitempty"`
	// PDF is a document's.
	PDF string `json:"pdf,omitempty"`
}

// Rendition is one encoding of a video or sound.
type Rendition struct {
	Name      string `json:"name"` // "240p", "audio", "aac", "opus"
	Key       string `json:"key"`  // a playlist, or the file itself
	MediaType string `json:"mediaType"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Bandwidth int    `json:"bandwidth"` // average bits per second
	Bytes     int64  `json:"bytes"`
}

// Event is the payload of the outbox events.
type Event struct {
	JobID         string `json:"jobId"`
	WorkspaceID   string `json:"workspaceId"`
	Kind          Kind   `json:"kind"`
	Ref           string `json:"ref,omitempty"`
	Status        Status `json:"status"`
	FailureCode   string `json:"failureCode,omitempty"`
	FailureReason string `json:"failureReason,omitempty"`
}

const (
	EventCompleted = "transcode.completed"
	EventFailed    = "transcode.failed"
)

// Migrate creates the job table. It is idempotent: it can run at every boot.
// The goose queue module and outbox.Migrate make theirs.
func Migrate(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return db.AutoMigrate(&Job{})
	}
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS "TranscodeJobs" (
			"id"             varchar(36) PRIMARY KEY,
			"workspace_id"   varchar(255) NOT NULL,
			"kind"           varchar(16) NOT NULL,
			"source_key"     varchar(1024) NOT NULL,
			"output_prefix"  varchar(1024) NOT NULL,
			"ref"            varchar(255) NOT NULL DEFAULT '',
			"status"         varchar(16) NOT NULL,
			"progress"       int NOT NULL DEFAULT 0,
			"tries"          int NOT NULL DEFAULT 0,
			"attempt"        int NOT NULL DEFAULT 0,
			"round"          int NOT NULL DEFAULT 0,
			"failure_code"   varchar(32) NOT NULL DEFAULT '',
			"failure_reason" text NOT NULL DEFAULT '',
			"result"         jsonb,
			"created_at"     timestamptz NOT NULL,
			"updated_at"     timestamptz NOT NULL,
			"started_at"     timestamptz,
			"finished_at"    timestamptz
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_transcode_jobs_workspace" ON "TranscodeJobs" ("workspace_id", "created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_transcode_jobs_status" ON "TranscodeJobs" ("status")`,
	} {
		if err := db.Exec(s).Error; err != nil {
			return err
		}
	}
	return nil
}

var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,36}$`)

func (r Request) check() error {
	if !r.Kind.valid() {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalid, r.Kind)
	}
	if !validID.MatchString(r.ID) {
		return fmt.Errorf("%w: bad ID", ErrInvalid)
	}
	if len(r.Ref) > 255 {
		return fmt.Errorf("%w: Ref is longer than 255 bytes", ErrInvalid)
	}
	if r.WorkspaceID == "" || len(r.WorkspaceID) > 255 || strings.ContainsAny(r.WorkspaceID, `/\`) || objectstore.ValidateKey(r.WorkspaceID) != nil {
		return fmt.Errorf("%w: bad workspace ID", ErrInvalid)
	}
	ws := objectstore.WorkspacePrefix(r.WorkspaceID)
	for what, key := range map[string]string{"SourceKey": r.SourceKey, "OutputPrefix": strings.TrimSuffix(r.OutputPrefix, "/")} {
		if objectstore.ValidateKey(key) != nil || !strings.HasPrefix(key, ws) {
			return fmt.Errorf("%w: %s must lie under %s", ErrInvalid, what, ws)
		}
	}
	// Room for "/<id>/<attempt>/240p/seg_00001.m4s".
	if len(r.OutputPrefix) > objectstore.MaxKeyLength-100 {
		return fmt.Errorf("%w: OutputPrefix is too long", ErrInvalid)
	}
	// Old tries are deleted; a source among them would go too.
	if strings.HasPrefix(r.SourceKey, strings.TrimSuffix(r.OutputPrefix, "/")+"/"+r.ID+"/") {
		return fmt.Errorf("%w: the source lies in the job's own output folder", ErrInvalid)
	}
	return nil
}

// Submit records a job and queues it, inside tx: neither happens unless tx
// commits. Give it the transaction that records the upload.
func Submit(tx *gorm.DB, r Request) (*Job, error) {
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	job := &Job{ID: r.ID, WorkspaceID: r.WorkspaceID, Kind: r.Kind, SourceKey: r.SourceKey, OutputPrefix: strings.TrimSuffix(r.OutputPrefix, "/"),
		Ref: r.Ref, Status: StatusQueued, CreatedAt: now, UpdatedAt: now}
	err := tx.Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(job)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			prior, err := Get(tx, r.WorkspaceID, r.ID)
			if errors.Is(err, ErrNotFound) { // another workspace's: say no more than that
				return fmt.Errorf("%w: this ID is taken", ErrInvalid)
			}
			job = prior
			return err
		}
		return enqueue(tx, job)
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// message is what the queue carries: the row has the rest, so a job already
// queued follows a change to it.
type message struct {
	JobID string `json:"jobId"`
	Round int    `json:"round"`
}

func enqueue(tx *gorm.DB, j *Job) error {
	_, err := queues.NewQueue(tx, nil).Push(QueueName, string(j.Kind), message{JobID: j.ID, Round: j.Round}, &queues.JobConfig{
		// The row decides when to give up (MaxTries); this only has to allow it.
		RetryLimit: MaxTries, RetryDelay: 15_000,
	})
	return err
}

// Get returns a workspace's job.
func Get(db *gorm.DB, workspaceID, id string) (*Job, error) {
	var j Job
	res := db.Where("workspace_id = ? AND id = ?", workspaceID, id).Limit(1).Find(&j)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, ErrNotFound
	}
	return &j, nil
}

// Cancel stops a job that has not finished. One that is running stops within
// seconds and what it wrote is removed; if its worker had died, that waits until
// the queue notices.
func Cancel(db *gorm.DB, workspaceID, id string) error {
	now := time.Now().UTC()
	res := db.Model(&Job{}).Where("workspace_id = ? AND id = ? AND status IN ?", workspaceID, id, []Status{StatusQueued, StatusRunning}).
		Updates(map[string]any{"status": StatusCancelled, "finished_at": now, "updated_at": now})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return stateError(db, workspaceID, id)
	}
	return nil
}

// Retry queues a failed or cancelled job again, with all its tries.
func Retry(tx *gorm.DB, workspaceID, id string) error {
	return tx.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Job{}).Where("workspace_id = ? AND id = ? AND status IN ?", workspaceID, id, []Status{StatusFailed, StatusCancelled}).
			Updates(map[string]any{"status": StatusQueued, "round": gorm.Expr("round + 1"), "tries": 0, "progress": 0, "failure_code": "", "failure_reason": "",
				"finished_at": nil, "updated_at": time.Now().UTC()})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return stateError(tx, workspaceID, id)
		}
		j, err := Get(tx, workspaceID, id)
		if err != nil {
			return err
		}
		return enqueue(tx, j)
	})
}

func stateError(db *gorm.DB, workspaceID, id string) error {
	j, err := Get(db, workspaceID, id)
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: it is %s", ErrState, j.Status)
}
