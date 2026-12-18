// Package pgstore keeps the ai package's usage, response cache and prompt
// templates in Postgres, so cost and prompt versions survive a restart.
//
// It uses database/sql and plain Postgres SQL; the caller opens the *sql.DB
// with the driver it already uses (pgx's stdlib, lib/pq). Call Migrate once at
// boot. Tables are AiUsage, AiResponseCache, AiPromptTemplates and
// AiPromptVersions.
//
//	s := pgstore.New(db)
//	if err := s.Migrate(ctx); err != nil { ... }
//	var sink core.UsageSink = s
//	var cache core.ResponseCache = s.Cache()
//	var prompts core.PromptStore = s.Prompts()
//	var versions core.PromptVersionStore = s.Prompts()
package pgstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thescaffold/gox-packages/libs/ai/core"
)

// DDL creates the tables. It is idempotent.
const DDL = `
CREATE TABLE IF NOT EXISTS "AiUsage" (
	id                 text PRIMARY KEY,
	provider           text NOT NULL DEFAULT '',
	model              text NOT NULL DEFAULT '',
	input_tokens       bigint NOT NULL DEFAULT 0,
	output_tokens      bigint NOT NULL DEFAULT 0,
	cache_read_tokens  bigint NOT NULL DEFAULT 0,
	cache_write_tokens bigint NOT NULL DEFAULT 0,
	cost_micro_usd     bigint NOT NULL DEFAULT 0,
	workspace_id       text NOT NULL DEFAULT '',
	run_id             text NOT NULL DEFAULT '',
	step_id            text NOT NULL DEFAULT '',
	at                 timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS "AiUsage_workspace_at" ON "AiUsage" (workspace_id, at);
CREATE INDEX IF NOT EXISTS "AiUsage_run" ON "AiUsage" (run_id) WHERE run_id <> '';

CREATE TABLE IF NOT EXISTS "AiResponseCache" (
	key        text PRIMARY KEY,
	response   jsonb NOT NULL,
	expires_at timestamptz
);
CREATE INDEX IF NOT EXISTS "AiResponseCache_expires" ON "AiResponseCache" (expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS "AiPromptTemplates" (
	id                text PRIMARY KEY,
	key               text NOT NULL,
	description       text NOT NULL DEFAULT '',
	active_version_id text NOT NULL DEFAULT '',
	workspace_id      text NOT NULL DEFAULT '',
	created_at        timestamptz NOT NULL DEFAULT now(),
	UNIQUE (key, workspace_id)
);

CREATE TABLE IF NOT EXISTS "AiPromptVersions" (
	id          text PRIMARY KEY,
	template_id text NOT NULL REFERENCES "AiPromptTemplates"(id) ON DELETE CASCADE,
	version     integer NOT NULL,
	body        text NOT NULL,
	variables   jsonb NOT NULL DEFAULT '[]',
	created_at  timestamptz NOT NULL,
	UNIQUE (template_id, version)
);
`

// Store implements core.UsageSink itself; Cache and Prompts give the other ports.
type Store struct {
	DB *sql.DB
	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// NewID makes row ids; defaults to 16 random bytes in hex.
	NewID func() string
}

// New returns a Store on db.
func New(db *sql.DB) *Store { return &Store{DB: db} }

// Migrate creates the tables if they are missing.
func (s *Store) Migrate(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, DDL)
	return err
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) newID() string {
	if s.NewID != nil {
		return s.NewID()
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

var _ core.UsageSink = (*Store)(nil)

// Record stores one usage event. Recording the same ID again is a no-op, so a
// retried call is never counted twice.
func (s *Store) Record(ctx context.Context, e core.UsageEvent) error {
	if e.ID == "" {
		return fmt.Errorf("%w: usage event has no id", core.ErrValidation)
	}
	at := e.At
	if at.IsZero() {
		at = s.now()
	}
	_, err := s.DB.ExecContext(ctx, `
INSERT INTO "AiUsage" (id, provider, model, input_tokens, output_tokens, cache_read_tokens,
	cache_write_tokens, cost_micro_usd, workspace_id, run_id, step_id, at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT (id) DO NOTHING`,
		e.ID, e.Provider, e.Model, e.Usage.InputTokens, e.Usage.OutputTokens,
		e.Usage.CacheReadTokens, e.Usage.CacheWriteTokens, int64(e.Cost),
		e.WorkspaceID, e.RunID, e.StepID, at.UTC())
	return err
}

// UsageTotal sums a workspace's recorded usage and cost in [from, to). A zero
// to means no upper bound.
func (s *Store) UsageTotal(ctx context.Context, workspaceID string, from, to time.Time) (core.Usage, core.MicroUSD, error) {
	if to.IsZero() {
		to = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	var u core.Usage
	var cost int64
	err := s.DB.QueryRowContext(ctx, `
SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
	COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_write_tokens),0),
	COALESCE(SUM(cost_micro_usd),0)
FROM "AiUsage" WHERE workspace_id = $1 AND at >= $2 AND at < $3`,
		workspaceID, from.UTC(), to.UTC()).Scan(&u.InputTokens, &u.OutputTokens,
		&u.CacheReadTokens, &u.CacheWriteTokens, &cost)
	return u, core.MicroUSD(cost), err
}

// Cache returns the response cache.
func (s *Store) Cache() core.ResponseCache { return cache{s} }

type cache struct{ s *Store }

// Get returns the cached response, or (nil, nil) on a miss or once it expired.
func (c cache) Get(ctx context.Context, key string) (*core.ChatResponse, error) {
	var raw []byte
	err := c.s.DB.QueryRowContext(ctx, `
SELECT response FROM "AiResponseCache"
WHERE key = $1 AND (expires_at IS NULL OR expires_at > $2)`, key, c.s.now().UTC()).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r core.ChatResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("ai cache %q: %w", key, err)
	}
	return &r, nil
}

// Set stores r under key, replacing any earlier entry. A ttl of zero or less
// keeps it until replaced.
func (c cache) Set(ctx context.Context, key string, r *core.ChatResponse, ttl time.Duration) error {
	if r == nil {
		return fmt.Errorf("%w: nil response", core.ErrValidation)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	var exp any
	if ttl > 0 {
		exp = c.s.now().Add(ttl).UTC()
	}
	_, err = c.s.DB.ExecContext(ctx, `
INSERT INTO "AiResponseCache" (key, response, expires_at) VALUES ($1, $2::jsonb, $3)
ON CONFLICT (key) DO UPDATE SET response = EXCLUDED.response, expires_at = EXCLUDED.expires_at`,
		key, string(raw), exp)
	return err
}

// SweepCache deletes expired cache entries and returns how many went.
func (s *Store) SweepCache(ctx context.Context) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`DELETE FROM "AiResponseCache" WHERE expires_at IS NOT NULL AND expires_at <= $1`, s.now().UTC())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
