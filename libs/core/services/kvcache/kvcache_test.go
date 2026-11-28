package kvcache

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/awesome-goose/goose/core"
	"github.com/awesome-goose/goose/modules/kv"
	"github.com/awesome-goose/goose/modules/kv/migrations"
	"github.com/awesome-goose/goose/modules/sql"
	"github.com/awesome-goose/goose/types"
	"github.com/thescaffold/gox-packages/libs/core/services"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The backend on a real Postgres, made the way the module makes it: from a container holding
// kv's bindings. KVCACHE_TEST_DB_HOST (and _PORT, _USER, _PASS); without it, the /tmp socket
// as root when one answers. KVCACHE_TEST_DB_NAME (default kvcache_test) is dropped and made
// again.

var _ services.CacheBackend = (*Backend)(nil)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type quiet struct{}

func (quiet) Debug(string, ...any)     {}
func (quiet) Info(string, ...any)      {}
func (quiet) Notice(string, ...any)    {}
func (quiet) Warning(string, ...any)   {}
func (quiet) Error(string, ...any)     {}
func (quiet) Critical(string, ...any)  {}
func (quiet) Alert(string, ...any)     {}
func (quiet) Emergency(string, ...any) {}

func open(t *testing.T) *gorm.DB {
	t.Helper()
	host := os.Getenv("KVCACHE_TEST_DB_HOST")
	port, _ := strconv.Atoi(env("KVCACHE_TEST_DB_PORT", "5432"))
	user, pass := env("KVCACHE_TEST_DB_USER", "postgres"), os.Getenv("KVCACHE_TEST_DB_PASS")
	if host == "" {
		c, err := net.DialTimeout("unix", fmt.Sprintf("/tmp/.s.PGSQL.%d", port), time.Second)
		if err != nil {
			t.Skip("KVCACHE_TEST_DB_HOST not set and no Postgres on /tmp: skipping (needs a real Postgres)")
		}
		_ = c.Close()
		host, user = "/tmp", env("KVCACHE_TEST_DB_USER", "root")
	}
	name := env("KVCACHE_TEST_DB_NAME", "kvcache_test")
	dsn := func(db string) string {
		return sql.PostgresDSN(&sql.Config{Dialect: "postgres", Host: host, Port: port, User: user, Pass: pass, Name: db, SSLMode: "disable", TimeZone: "UTC"})
	}
	quietLog := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}
	admin, err := gorm.Open(postgres.Open(dsn("postgres")), quietLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`, `CREATE DATABASE "` + name + `"`} {
		if err := admin.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if d, _ := admin.DB(); d != nil {
		_ = d.Close()
	}
	db, err := gorm.Open(postgres.Open(dsn(name)), quietLog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, _ := db.DB(); d != nil {
			_ = d.Close()
		}
	})
	if err := sql.Migrate(db, migrations.Migrations()); err != nil {
		t.Fatal(err)
	}
	return db
}

// attached is a Backend attached to a container holding what kv.Root and sql.Root register.
func attached(t *testing.T, db *gorm.DB, group string) *Backend {
	t.Helper()
	c := core.NewContainer()
	for _, r := range []any{
		func() *sql.Db { return &sql.Db{DB: db} },
		func() types.Log { return quiet{} },
		func() *kv.Config { return &kv.Config{Group: group} },
	} {
		if err := c.Register(r, "", true); err != nil {
			t.Fatal(err)
		}
	}
	b := New()
	b.Attach(c)
	return b
}

func TestBackend(t *testing.T) {
	db := open(t)
	// two backends on one database and group: what two web replicas are
	a, b := attached(t, db, "cache"), attached(t, db, "cache")

	t.Run("one process writes, the other reads", func(t *testing.T) {
		a.Set("k", "v", time.Minute)
		if v, ok := b.Get("k"); !ok || v != "v" {
			t.Fatalf("get: %q %v", v, ok)
		}
		if d := b.TTL("k"); d < 58*time.Second || d > time.Minute {
			t.Fatalf("TTL %s", d)
		}
		a.Set("k", "w", 0)
		if v, _ := b.Get("k"); v != "w" {
			t.Fatalf("overwrite: %q", v)
		}
		if d := b.TTL("k"); d != 0 {
			t.Fatalf("no expiry has TTL %s", d)
		}
		b.Del("k")
		if _, ok := a.Get("k"); ok {
			t.Fatal("deleted key still there")
		}
		if _, ok := a.Get("never"); ok || a.TTL("never") != 0 {
			t.Fatal("missing key found")
		}
	})

	t.Run("expiry", func(t *testing.T) {
		a.Set("e", "v", 300*time.Millisecond)
		time.Sleep(400 * time.Millisecond)
		if _, ok := b.Get("e"); ok {
			t.Fatal("expired key found")
		}
		if !b.Setnx("e", "again", time.Minute) {
			t.Fatal("setnx refused an expired key")
		}
		if prev := a.Getset("e", "x", time.Minute); prev != "again" {
			t.Fatalf("getset previous %q", prev)
		}
		a.Set("ge", "old", 100*time.Millisecond)
		time.Sleep(200 * time.Millisecond)
		if prev := b.Getset("ge", "new", 0); prev != "" {
			t.Fatalf("expired key's previous %q", prev)
		}
	})

	t.Run("one lock among many", func(t *testing.T) {
		var wins int
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				be := a
				if i%2 == 1 {
					be = b
				}
				if be.Setnx("lock", strconv.Itoa(i), time.Minute) {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		if wins != 1 {
			t.Fatalf("%d winners", wins)
		}
	})

	t.Run("incr", func(t *testing.T) {
		if n := a.Incr("c"); n != 1 {
			t.Fatalf("first incr %d", n)
		}
		if n := b.Incr("c"); n != 2 {
			t.Fatalf("second incr %d", n)
		}
		if v, _ := a.Get("c"); v != "2" {
			t.Fatalf("a counter reads %q", v)
		}
		// the throttler's shape: Setnx with a ttl, then Incr keeps it
		if !a.Setnx("r", "1", time.Minute) {
			t.Fatal("setnx")
		}
		if n := b.Incr("r"); n != 2 {
			t.Fatalf("incr after setnx %d", n)
		}
		if d := a.TTL("r"); d < 50*time.Second {
			t.Fatalf("incr dropped the ttl: %s", d)
		}
		a.Set("s", "abc", 0)
		if n := a.Incr("s"); n != 1 {
			t.Fatalf("non-integer incr %d", n)
		}
		var wg sync.WaitGroup
		for i := 0; i < 40; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i%2 == 0 {
					a.Incr("cc")
				} else {
					b.Incr("cc")
				}
			}(i)
		}
		wg.Wait()
		if v, _ := a.Get("cc"); v != "40" {
			t.Fatalf("40 concurrent incrs: %q", v)
		}
	})

	t.Run("groups don't see each other", func(t *testing.T) {
		other := attached(t, db, "other")
		a.Set("g", "mine", 0)
		if _, ok := other.Get("g"); ok {
			t.Fatal("another group read the key")
		}
	})

	t.Run("not attached, no kv bindings, or a store with no database: fails safe", func(t *testing.T) {
		for name, be := range map[string]*Backend{"unattached": New(), "empty container": func() *Backend {
			x := New()
			x.Attach(core.NewContainer())
			return x
		}(), "kv processed before sql.Root": From(&kv.KV{})} {
			be.Set("k", "v", time.Minute)
			be.Del("k")
			if _, ok := be.Get("k"); ok || be.Setnx("k", "v", time.Minute) || be.Getset("k", "v", 0) != "" || be.Incr("k") != 0 || be.TTL("k") != 0 {
				t.Fatalf("%s: a call did not fail safe", name)
			}
		}
	})
}
