// Package outbox is a transactional outbox: an event is written in the same
// database transaction as the change that caused it, then a relay publishes it
// to the in-process bus. An event therefore exists if and only if its change
// committed, and a crash between commit and publish loses nothing (delivery is
// at-least-once; consumers dedupe on the event ID).
//
// It is opt-in and independent of core/events: the Bus is unchanged, and any
// type with Publish(eventType string, payload any) can be the target.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Event is one outbox row.
type Event struct {
	ID            string          `gorm:"primaryKey;type:varchar(36)" json:"id"`
	Seq           int64           `gorm:"autoIncrement;uniqueIndex" json:"seq"`
	Name          string          `gorm:"type:varchar(255);not null" json:"name"`
	Payload       json.RawMessage `gorm:"type:jsonb" json:"payload"`
	CreatedAt     time.Time       `json:"createdAt"`
	PublishedAt   *time.Time      `gorm:"index" json:"publishedAt,omitempty"`
	Attempts      int             `json:"attempts"`
	NextAttemptAt time.Time       `gorm:"index" json:"nextAttemptAt"`
	LastError     *string         `gorm:"type:text" json:"lastError,omitempty"`
	// Parked rows exceeded MaxAttempts and wait for an operator.
	Parked bool `gorm:"index" json:"parked"`
	// Key orders events within a subject (AddKeyed, Relay.PerKey). Empty for
	// Add, and then left out of the INSERT, so a table made before the
	// column existed keeps working for callers that never key events.
	Key string `gorm:"type:varchar(255);not null;default:''" json:"key,omitempty"`
}

func (Event) TableName() string { return "EventOutbox" }

// Migrate creates the outbox table and its indexes. It is idempotent: it can run
// at every boot. On Postgres it uses explicit DDL, because GORM's AutoMigrate
// mishandles the mixed-case table name once the table exists.
func Migrate(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" {
		return db.AutoMigrate(&Event{})
	}
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS "EventOutbox" (
			"id"              varchar(36) PRIMARY KEY,
			"seq"             BIGINT GENERATED ALWAYS AS IDENTITY,
			"name"            varchar(255) NOT NULL,
			"payload"         jsonb,
			"created_at"      timestamptz,
			"published_at"    timestamptz,
			"attempts"        int NOT NULL DEFAULT 0,
			"next_attempt_at" timestamptz,
			"last_error"      text,
			"parked"          boolean NOT NULL DEFAULT false
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_event_outbox_seq" ON "EventOutbox" ("seq")`,
		`CREATE INDEX IF NOT EXISTS "idx_event_outbox_pending" ON "EventOutbox" ("published_at", "parked", "seq")`,
	} {
		if err := db.Exec(s).Error; err != nil {
			return err
		}
	}
	for _, s := range KeyDDL {
		if err := db.Exec(s).Error; err != nil {
			return err
		}
	}
	return nil
}

// KeyDDL adds the ordering key to a Postgres outbox table made before it
// existed (Migrate runs it; an app that creates the table itself runs it to
// use AddKeyed or Relay.PerKey). Idempotent.
var KeyDDL = []string{
	`ALTER TABLE "EventOutbox" ADD COLUMN IF NOT EXISTS "key" varchar(255) NOT NULL DEFAULT ''`,
	`CREATE INDEX IF NOT EXISTS "idx_event_outbox_key_pending" ON "EventOutbox" ("key", "seq") WHERE "published_at" IS NULL AND NOT "parked"`,
}

// Add records an event inside the caller's transaction (tx must be the
// transaction that makes the change). Rolling the transaction back removes it.
func Add(tx *gorm.DB, name string, payload any) (string, error) {
	return AddKeyed(tx, name, "", payload)
}

// AddKeyed is Add with an ordering key, such as the subject the event is
// about. With Relay.PerKey, a failing event holds back only later events
// with its key. The table needs the key column (Migrate, or KeyDDL).
func AddKeyed(tx *gorm.DB, name, key string, payload any) (string, error) {
	if name == "" {
		return "", errors.New("outbox: event name is required")
	}
	if len(key) > 255 {
		return "", errors.New("outbox: key is longer than 255 bytes")
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("outbox: payload: %w", err)
	}
	e := Event{ID: uuid.NewString(), Name: name, Payload: b, CreatedAt: time.Now(), NextAttemptAt: time.Now(), Key: key}
	create := tx
	if key == "" {
		create = tx.Omit("Key") // a table without the key column still works
	}
	if err := create.Create(&e).Error; err != nil {
		return "", err
	}
	return e.ID, nil
}

// Publisher is satisfied by core/events.Bus.
type Publisher interface {
	Publish(eventType string, payload any)
}

// CheckedPublisher is a Publisher that can refuse an event: when Relay.Bus
// implements it, the relay calls PublishChecked instead of Publish, and an
// error counts as a failed delivery (attempts, backoff, parking), the same as
// a panicking subscriber. core/events/durable's Bridge implements it, so an
// event the bridge could not enqueue is retried rather than lost.
type CheckedPublisher interface {
	Publisher
	PublishChecked(eventType string, payload any) error
}

// Delivery is what a subscriber receives as payload: the event ID (for
// de-duplication) and the decoded body.
type Delivery struct {
	ID      string
	Payload map[string]any
	Raw     json.RawMessage
}

// EventID is the outbox event's ID: consumers that do not import this
// package read it through interface{ EventID() string }.
func (d Delivery) EventID() string { return d.ID }

// RawJSON is the event body as recorded (interface{ RawJSON() json.RawMessage }).
func (d Delivery) RawJSON() json.RawMessage { return d.Raw }

// Relay publishes pending events in order.
type Relay struct {
	DB          *gorm.DB
	Bus         Publisher
	Batch       int                             // rows per drain (default 100)
	MaxAttempts int                             // park after this many failures (default 10)
	Backoff     func(attempt int) time.Duration // default 1s * 2^(attempt-1), capped at 5m
	Now         func() time.Time
	// PerKey orders events per key instead of globally: an event that fails
	// (or waits out its backoff) holds back only later events with the same
	// key, so one failing subject does not stall the relay. Events added
	// without a key share the empty key. Needs the key column (Migrate, or
	// KeyDDL). Off by default: one global order, as before.
	PerKey bool
}

func (r *Relay) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Relay) batch() int {
	if r.Batch > 0 {
		return r.Batch
	}
	return 100
}

func (r *Relay) maxAttempts() int {
	if r.MaxAttempts > 0 {
		return r.MaxAttempts
	}
	return 10
}

func (r *Relay) backoff(attempt int) time.Duration {
	if r.Backoff != nil {
		return r.Backoff(attempt)
	}
	d := time.Second << min(attempt-1, 8)
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

// Drain publishes up to one batch of due events, in order, and returns how many were
// published. Rows are claimed with FOR UPDATE SKIP LOCKED where the database
// supports it, so several relays can run without double publishing.
func (r *Relay) Drain(ctx context.Context) (int, error) {
	published := 0
	err := r.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []Event
		now := r.now()
		q := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("published_at IS NULL AND parked = ?", false)
		if r.PerKey {
			// Only events that can go now: due, with no earlier event of
			// their key still waiting out a backoff. So a key that is
			// backing off cannot fill the batch and starve the others.
			q = q.Where("next_attempt_at <= ?", now).
				Where(`NOT EXISTS (SELECT 1 FROM "EventOutbox" w WHERE w."key" = "EventOutbox"."key" AND w.seq < "EventOutbox".seq
					AND w.published_at IS NULL AND NOT w.parked AND w.next_attempt_at > ?)`, now)
		}
		if err := q.Order("seq ASC").Limit(r.batch()).Find(&rows).Error; err != nil {
			return err
		}
		held := map[string]bool{} // PerKey: keys held back in this drain
		for _, e := range rows {
			if r.PerKey && held[e.Key] {
				continue
			}
			// An event waiting out its backoff holds back everything after it
			// (or, PerKey, everything after it with its key), so a later
			// event never overtakes an earlier one. Only parked events are
			// skipped (they need an operator).
			if e.NextAttemptAt.After(now) {
				if r.PerKey {
					held[e.Key] = true
					continue
				}
				break
			}
			if perr := r.publish(e); perr != nil {
				e.Attempts++
				msg := perr.Error()
				upd := map[string]any{"attempts": e.Attempts, "last_error": msg}
				if e.Attempts >= r.maxAttempts() {
					upd["parked"] = true
				} else {
					upd["next_attempt_at"] = now.Add(r.backoff(e.Attempts))
				}
				if err := tx.Model(&Event{}).Where("id = ?", e.ID).Updates(upd).Error; err != nil {
					return err
				}
				// Keep order: do not publish later events past a failing one.
				if r.PerKey {
					held[e.Key] = true
					continue
				}
				break
			}
			t := now
			if err := tx.Model(&Event{}).Where("id = ?", e.ID).Updates(map[string]any{"published_at": t, "last_error": nil}).Error; err != nil {
				return err
			}
			published++
		}
		return nil
	})
	return published, err
}

// publish hands one event to the bus; a panicking subscriber is a failure.
func (r *Relay) publish(e Event) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("subscriber panicked: %v", rec)
		}
	}()
	var body map[string]any
	_ = json.Unmarshal(e.Payload, &body)
	d := Delivery{ID: e.ID, Payload: body, Raw: e.Payload}
	if cp, ok := r.Bus.(CheckedPublisher); ok {
		return cp.PublishChecked(e.Name, d)
	}
	r.Bus.Publish(e.Name, d)
	return nil
}

// Run drains on an interval until ctx ends.
func (r *Relay) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		for {
			n, err := r.Drain(ctx)
			if err != nil || n < r.batch() {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Unpark makes a parked event eligible again (operator action).
func Unpark(db *gorm.DB, id string) error {
	return db.Model(&Event{}).Where("id = ?", id).
		Updates(map[string]any{"parked": false, "attempts": 0, "next_attempt_at": time.Now()}).Error
}
