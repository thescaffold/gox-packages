package pgstore_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/thescaffold/gox-packages/libs/ai/core"
	"github.com/thescaffold/gox-packages/libs/ai/pgstore"
)

// Needs Postgres: set AI_TEST_DB_URL. Each test runs in its own schema.
func open(t *testing.T) *pgstore.Store {
	t.Helper()
	dsn := os.Getenv("AI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("AI_TEST_DB_URL not set; skipping Postgres test")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("ai_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	sep := "?"
	for _, c := range dsn {
		if c == '?' {
			sep = "&"
		}
	}
	db, err := sql.Open("pgx", dsn+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := pgstore.New(db)
	ctx := context.Background()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	return s
}

func TestUsageIsIdempotentOnID(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	e := core.UsageEvent{ID: "call-1", Provider: "anthropic", Model: "claude-opus-5-5",
		Usage: core.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 5}, Cost: 1234,
		WorkspaceID: "ws1", RunID: "r1", StepID: "s1", At: at}
	for i := 0; i < 3; i++ {
		if err := s.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	e2 := e
	e2.ID, e2.Cost, e2.Usage = "call-2", 1000, core.Usage{InputTokens: 1, OutputTokens: 1}
	if err := s.Record(ctx, e2); err != nil {
		t.Fatal(err)
	}
	other := e
	other.ID, other.WorkspaceID = "call-3", "ws2"
	if err := s.Record(ctx, other); err != nil {
		t.Fatal(err)
	}
	u, cost, err := s.UsageTotal(ctx, "ws1", at.Add(-time.Hour), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if cost != 2234 || u.InputTokens != 101 || u.OutputTokens != 21 || u.CacheReadTokens != 5 {
		t.Fatalf("total = %+v %d", u, cost)
	}
	if _, cost, _ := s.UsageTotal(ctx, "ws1", at.Add(time.Minute), time.Time{}); cost != 0 {
		t.Fatalf("window: %d", cost)
	}
	if err := s.Record(ctx, core.UsageEvent{}); !errors.Is(err, core.ErrValidation) {
		t.Fatalf("empty id: %v", err)
	}
}

func TestResponseCacheTTL(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	c := s.Cache()
	if r, err := c.Get(ctx, "k"); r != nil || err != nil {
		t.Fatalf("miss = %v %v", r, err)
	}
	want := &core.ChatResponse{Message: core.AssistantText("hi"),
		StopReason: core.StopEndTurn, Usage: core.Usage{InputTokens: 3}, Provider: "anthropic", Model: "m"}
	if err := c.Set(ctx, "k", want, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, "forever", want, 0); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, "k")
	if err != nil || got == nil || got.Model != "m" || got.Usage.InputTokens != 3 || got.Message.Content.PlainText() != "hi" {
		t.Fatalf("hit = %+v %v", got, err)
	}
	now = now.Add(time.Minute)
	if r, _ := c.Get(ctx, "k"); r != nil {
		t.Fatal("expired entry returned")
	}
	if r, _ := c.Get(ctx, "forever"); r == nil {
		t.Fatal("no-ttl entry missing")
	}
	if n, err := s.SweepCache(ctx); err != nil || n != 1 {
		t.Fatalf("sweep = %d %v", n, err)
	}
	if err := c.Set(ctx, "k", want, time.Minute); err != nil {
		t.Fatal(err)
	}
	if r, _ := c.Get(ctx, "k"); r == nil {
		t.Fatal("reset entry missing")
	}
}

func TestPromptsPreferOverrideAndVersionInOrder(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	p := s.Prompts()
	def, err := p.CreateTemplate(ctx, "ai.reviewer.system", "Reviewer", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateTemplate(ctx, "ai.reviewer.system", "again", ""); !errors.Is(err, pgstore.ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	over, err := p.CreateTemplate(ctx, "ai.reviewer.system", "Ours", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := p.GetByKey(ctx, "ai.reviewer.system", "ws1"); got == nil || got.ID != over.ID {
		t.Fatalf("override not preferred: %+v", got)
	}
	if got, _ := p.GetByKey(ctx, "ai.reviewer.system", "ws2"); got == nil || got.ID != def.ID {
		t.Fatalf("default not used: %+v", got)
	}
	if _, err := p.GetByKey(ctx, "nope", "ws1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := p.GetActive(ctx, def.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("no active: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := p.AddVersion(ctx, def.ID, fmt.Sprintf("body %d {{name}}", i), []string{"name"})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	vs, err := p.Versions(ctx, def.ID)
	if err != nil || len(vs) != 10 {
		t.Fatalf("versions = %d %v", len(vs), err)
	}
	for i, v := range vs {
		if v.Version != i+1 || len(v.Variables) != 1 || v.Variables[0] != "name" {
			t.Fatalf("version %d = %+v", i, v)
		}
	}
	if err := p.Activate(ctx, def.ID, vs[3].ID); err != nil {
		t.Fatal(err)
	}
	act, err := p.GetActive(ctx, def.ID)
	if err != nil || act.ID != vs[3].ID || act.Body != vs[3].Body {
		t.Fatalf("active = %+v %v", act, err)
	}
	if got, err := p.Get(ctx, vs[0].ID); err != nil || got.Version != 1 {
		t.Fatalf("get = %+v %v", got, err)
	}
	if err := p.Activate(ctx, over.ID, vs[0].ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign version: %v", err)
	}
	if _, err := p.AddVersion(ctx, "missing", "x", nil); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing template: %v", err)
	}
	if _, err := p.Get(ctx, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing version: %v", err)
	}
}
