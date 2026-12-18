package ratelimit

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// Daily quotas (R1): how much of something a key may use per day, such as a
// mailbox's sends. Unlike the request limiter they are exact and durable:
// Reserve takes units only if the whole amount fits under the limit (so
// concurrent callers can never overshoot it), Refund gives back units that
// were not used (a send that failed), and SQLQuotas keeps the counts in a
// logged Postgres table, so a restart does not reset a day.

// Day is the calendar day t falls on in loc (UTC when loc is nil), the key
// a quota counts under. A mailbox capped per its owner's day passes the
// owner's location.
func Day(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("2006-01-02")
}

// ErrQuotaArgs: a non-positive amount or limit, or a malformed day.
var ErrQuotaArgs = errors.New("ratelimit: quota amount and limit must be positive and day YYYY-MM-DD")

// Quotas count daily use per key.
type Quotas interface {
	// Reserve takes n units of key's quota for day if used+n stays within
	// limit, and returns the use after (ok) or the use as it stands
	// (refused, nothing taken).
	Reserve(ctx context.Context, key, day string, n, limit int64) (used int64, ok bool, err error)
	// Refund gives back up to n units taken earlier the same day (never
	// below zero), and returns the use after.
	Refund(ctx context.Context, key, day string, n int64) (int64, error)
	// Used is key's use on day (0 when none).
	Used(ctx context.Context, key, day string) (int64, error)
}

func validDay(day string) bool {
	_, err := time.Parse("2006-01-02", day)
	return err == nil
}

// MemoryQuotas count in this process only (tests, one-process tools).
type MemoryQuotas struct {
	mu   sync.Mutex
	used map[string]int64
}

// NewMemoryQuotas makes empty MemoryQuotas.
func NewMemoryQuotas() *MemoryQuotas { return &MemoryQuotas{used: map[string]int64{}} }

func (q *MemoryQuotas) Reserve(_ context.Context, key, day string, n, limit int64) (int64, bool, error) {
	if n <= 0 || limit <= 0 || !validDay(day) {
		return 0, false, ErrQuotaArgs
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	k := key + "\x00" + day
	if q.used[k]+n > limit {
		return q.used[k], false, nil
	}
	q.used[k] += n
	return q.used[k], true, nil
}

func (q *MemoryQuotas) Refund(_ context.Context, key, day string, n int64) (int64, error) {
	if n <= 0 || !validDay(day) {
		return 0, ErrQuotaArgs
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	k := key + "\x00" + day
	q.used[k] = max(q.used[k]-n, 0)
	return q.used[k], nil
}

func (q *MemoryQuotas) Used(_ context.Context, key, day string) (int64, error) {
	if !validDay(day) {
		return 0, ErrQuotaArgs
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used[key+"\x00"+day], nil
}

// SQLQuotas count in Postgres, shared by every process, one atomic statement
// per call. MigrateQuotas creates the table.
type SQLQuotas struct {
	DB *sql.DB
	// Keep is how many days of counts are kept (default 35); older days are
	// swept now and then.
	Keep int
	mu   sync.Mutex
	hits int
}

// MigrateQuotas creates the quota table. Idempotent.
func MigrateQuotas(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS "CoreQuotas" (
		"key"  varchar(255) NOT NULL,
		"day"  date         NOT NULL,
		"used" bigint       NOT NULL CHECK ("used" >= 0),
		PRIMARY KEY ("key", "day")
	)`)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS "idx_core_quotas_day" ON "CoreQuotas" ("day")`)
	return err
}

func (q *SQLQuotas) Reserve(ctx context.Context, key, day string, n, limit int64) (int64, bool, error) {
	if n <= 0 || limit <= 0 || !validDay(day) {
		return 0, false, ErrQuotaArgs
	}
	if n > limit {
		used, err := q.Used(ctx, key, day)
		return used, false, err
	}
	// Insert the day's first use, or add to it only while it fits: a
	// refused add updates nothing and returns no row.
	var used int64
	err := q.DB.QueryRowContext(ctx, `INSERT INTO "CoreQuotas" ("key", "day", "used") VALUES ($1, $2::date, $3)
		ON CONFLICT ("key", "day") DO UPDATE SET "used" = "CoreQuotas"."used" + EXCLUDED."used"
		WHERE "CoreQuotas"."used" + EXCLUDED."used" <= $4
		RETURNING "used"`, key, day, n, limit).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		used, err = q.Used(ctx, key, day)
		return used, false, err
	}
	if err != nil {
		return 0, false, err
	}
	q.sweep(ctx, day)
	return used, true, nil
}

func (q *SQLQuotas) Refund(ctx context.Context, key, day string, n int64) (int64, error) {
	if n <= 0 || !validDay(day) {
		return 0, ErrQuotaArgs
	}
	var used int64
	err := q.DB.QueryRowContext(ctx, `UPDATE "CoreQuotas" SET "used" = greatest("used" - $3, 0)
		WHERE "key" = $1 AND "day" = $2::date RETURNING "used"`, key, day, n).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

func (q *SQLQuotas) Used(ctx context.Context, key, day string) (int64, error) {
	if !validDay(day) {
		return 0, ErrQuotaArgs
	}
	var used int64
	err := q.DB.QueryRowContext(ctx, `SELECT "used" FROM "CoreQuotas" WHERE "key" = $1 AND "day" = $2::date`, key, day).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

// sweep drops days older than Keep, now and then.
func (q *SQLQuotas) sweep(ctx context.Context, day string) {
	q.mu.Lock()
	q.hits++
	due := q.hits%1000 == 0
	q.mu.Unlock()
	if !due {
		return
	}
	keep := q.Keep
	if keep <= 0 {
		keep = 35
	}
	_, _ = q.DB.ExecContext(ctx, `DELETE FROM "CoreQuotas" WHERE "day" < $1::date - $2::int`, day, keep)
}
