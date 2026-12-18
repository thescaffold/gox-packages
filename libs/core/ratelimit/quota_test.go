package ratelimit

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDayFollowsTheLocation(t *testing.T) {
	at := time.Date(2026, 12, 18, 23, 30, 0, 0, time.UTC)
	lagos, _ := time.LoadLocation("Africa/Lagos")
	if Day(at, nil) != "2026-12-18" || Day(at, lagos) != "2026-12-19" {
		t.Fatal(Day(at, nil), Day(at, lagos))
	}
}

// quotaContract is what every Quotas must do.
func quotaContract(t *testing.T, q Quotas, key string) {
	t.Helper()
	ctx := context.Background()
	day := "2026-12-18"
	if used, ok, err := q.Reserve(ctx, key, day, 3, 5); err != nil || !ok || used != 3 {
		t.Fatal(used, ok, err)
	}
	// The whole amount fits or nothing is taken.
	if used, ok, err := q.Reserve(ctx, key, day, 3, 5); err != nil || ok || used != 3 {
		t.Fatal("overshot the limit", used, ok, err)
	}
	if used, ok, _ := q.Reserve(ctx, key, day, 2, 5); !ok || used != 5 {
		t.Fatal(used, ok)
	}
	// A failed send gives its unit back.
	if used, err := q.Refund(ctx, key, day, 1); err != nil || used != 4 {
		t.Fatal(used, err)
	}
	if used, _ := q.Refund(ctx, key, day, 99); used != 0 {
		t.Fatal("refund below zero", used)
	}
	// Days are counted apart; an amount above the limit never fits.
	if used, _ := q.Used(ctx, key, "2026-12-19"); used != 0 {
		t.Fatal(used)
	}
	if _, ok, _ := q.Reserve(ctx, key, "2026-12-19", 6, 5); ok {
		t.Fatal("an amount above the limit was taken")
	}
	if _, _, err := q.Reserve(ctx, key, "18/12/2026", 1, 5); !errors.Is(err, ErrQuotaArgs) {
		t.Fatal(err)
	}
	if _, _, err := q.Reserve(ctx, key, day, 0, 5); !errors.Is(err, ErrQuotaArgs) {
		t.Fatal(err)
	}
	if used, _ := q.Refund(ctx, key+"-none", day, 1); used != 0 {
		t.Fatal(used)
	}
}

func TestMemoryQuotas(t *testing.T) { quotaContract(t, NewMemoryQuotas(), "mailbox:1") }

func TestSQLQuotas(t *testing.T) {
	dsn := os.Getenv("RATELIMIT_TEST_DB_URL")
	if dsn == "" {
		t.Skip("RATELIMIT_TEST_DB_URL not set")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := MigrateQuotas(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := MigrateQuotas(ctx, db); err != nil {
		t.Fatal("not idempotent", err)
	}
	q := &SQLQuotas{DB: db}
	quotaContract(t, q, "mailbox:"+time.Now().Format(time.RFC3339Nano))

	// Concurrent reservations never overshoot.
	key := "conc:" + time.Now().Format(time.RFC3339Nano)
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, took, err := q.Reserve(ctx, key, "2026-12-18", 1, 25); err == nil && took {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if used, _ := q.Used(ctx, key, "2026-12-18"); ok.Load() != 25 || used != 25 {
		t.Fatalf("took %d, used %d (limit 25)", ok.Load(), used)
	}
}
