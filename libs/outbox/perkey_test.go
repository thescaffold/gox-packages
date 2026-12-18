package outbox

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"
)

func keyedDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := testDB(t)
	if err := db.Exec(`ALTER TABLE "EventOutbox" ADD COLUMN "key" varchar(255) NOT NULL DEFAULT ''`).Error; err != nil {
		t.Fatal(err)
	}
	return db
}

func addKeyed(t *testing.T, tx *gorm.DB, seq int64, name, key string) {
	t.Helper()
	id, err := AddKeyed(tx, name, key, map[string]any{"n": seq})
	if err != nil {
		t.Fatal(err)
	}
	tx.Model(&Event{}).Where("id = ?", id).Update("seq", seq)
}

// Add works on a table made before the key column existed (the other tests'
// table has none): keying is opt-in.
func TestAddNeedsNoKeyColumn(t *testing.T) {
	db := testDB(t)
	if _, err := Add(db, "x.plain", nil); err != nil {
		t.Fatal(err)
	}
}

func TestPerKeyAFailingSubjectHoldsBackOnlyItself(t *testing.T) {
	db := keyedDB(t)
	_ = db.Transaction(func(tx *gorm.DB) error {
		addKeyed(t, tx, 1, "lead.bad", "lead-a")
		addKeyed(t, tx, 2, "lead.next", "lead-a")
		addKeyed(t, tx, 3, "lead.ok", "lead-b")
		addKeyed(t, tx, 4, "plain", "")
		return nil
	})
	now := time.Now()
	b := &bus{panicOn: "lead.bad"}
	r := &Relay{DB: db, Bus: b, PerKey: true, Now: func() time.Time { return now }, Backoff: func(int) time.Duration { return time.Minute }}
	n, err := r.Drain(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(b.names) != 2 || b.names[0] != "lead.ok" || b.names[1] != "plain" {
		t.Fatalf("other keys must go past a failing one: %d %v", n, b.names)
	}
	// Still backing off: lead-a's later event waits too.
	if n, _ := r.Drain(context.Background()); n != 0 {
		t.Fatalf("published %d during the backoff", n)
	}
	now = now.Add(2 * time.Minute)
	b.panicOn = ""
	if n, _ := r.Drain(context.Background()); n != 2 {
		t.Fatalf("published %d after the backoff", n)
	}
	if b.names[2] != "lead.bad" || b.names[3] != "lead.next" {
		t.Fatalf("order within the key: %v", b.names)
	}
}

// A key backing off cannot fill the batch and starve other keys.
func TestPerKeyABackingOffKeyDoesNotStarveOthers(t *testing.T) {
	db := keyedDB(t)
	_ = db.Transaction(func(tx *gorm.DB) error {
		addKeyed(t, tx, 1, "stuck", "a")
		for i := int64(2); i <= 6; i++ {
			addKeyed(t, tx, i, "queued", "a")
		}
		addKeyed(t, tx, 7, "free", "b")
		return nil
	})
	now := time.Now()
	db.Model(&Event{}).Where("seq = 1").Updates(map[string]any{"attempts": 1, "next_attempt_at": now.Add(time.Hour)})
	b := &bus{}
	r := &Relay{DB: db, Bus: b, PerKey: true, Batch: 3, Now: func() time.Time { return now }}
	if n, _ := r.Drain(context.Background()); n != 1 || b.names[0] != "free" {
		t.Fatalf("%d %v", n, b.names)
	}
	// Without PerKey the stuck event holds everything back, as before.
	db2 := keyedDB(t)
	_ = db2.Transaction(func(tx *gorm.DB) error { addKeyed(t, tx, 1, "stuck", "a"); addKeyed(t, tx, 2, "free", "b"); return nil })
	db2.Model(&Event{}).Where("seq = 1").Updates(map[string]any{"attempts": 1, "next_attempt_at": now.Add(time.Hour)})
	b2 := &bus{}
	if n, _ := (&Relay{DB: db2, Bus: b2, Now: func() time.Time { return now }}).Drain(context.Background()); n != 0 {
		t.Fatalf("global order broken: %d", n)
	}
}

func TestAddKeyedRejectsALongKey(t *testing.T) {
	db := keyedDB(t)
	long := make([]byte, 256)
	for i := range long {
		long[i] = 'k'
	}
	if _, err := AddKeyed(db, "x", string(long), nil); err == nil {
		t.Fatal("a 256-byte key was accepted")
	}
}
