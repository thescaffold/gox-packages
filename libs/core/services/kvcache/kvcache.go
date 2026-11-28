// Package kvcache is a services.CacheBackend over Goose's kv module: the cache lives in the
// application's own database, so every process on that database shares it.
//
// MemoryBackend keeps one copy per process. That is fine for a single process, but a server
// that runs several (web replicas behind a load balancer) needs what one process wrote to be
// visible to the next. Pending registrations, one-time codes, OAuth state, locks and rate
// counters are all written by one request and read by another. Goose's kv does SetNX, GetSet
// and IncrBy under a row lock, with (group, key) unique, so they are exact across processes.
//
// A kv.KV gets its database from the container, so a Backend is made first (the services take
// it when the module is built) and attached to the container in the module's Configure. It
// takes the container's kv.KV on first use, after the kernel has booted. The host imports
// kv.Root after its sql.Root: Goose shares the first declaration of a type, so a kv (or any
// sql.Child) processed before the root gets a store with no database. A store like that
// fails safe here, with an error saying so, instead of panicking.
//
// CacheBackend has no errors. A failed call is logged and fails safe:
//   - a read is a miss;
//   - Setnx is false, so a lock looks held;
//   - Getset is "";
//   - Incr is 0, so a rate limit lets the request through instead of refusing everyone while
//     the database is away.
package kvcache

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/awesome-goose/goose/modules/kv"
	"github.com/awesome-goose/goose/types"
)

// Backend implements services.CacheBackend over a kv.KV.
type Backend struct {
	mu        sync.Mutex
	container types.Container
	store     *kv.KV
}

// New returns a Backend with no store yet; Attach gives it the container to fill one from.
func New() *Backend { return &Backend{} }

// Attach records the container that holds the kv module's bindings (*sql.Db, types.Log,
// *kv.Config).
func (b *Backend) Attach(c types.Container) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.container = c
}

// From wraps an existing kv.KV (tests, or a host that resolves its own).
func From(store *kv.KV) *Backend { return &Backend{store: store} }

// kv returns the store, filling it from the container on first use. A failed fill is tried
// again on the next call.
func (b *Backend) kv() (*kv.KV, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.store != nil {
		return b.store, nil
	}
	if b.container == nil {
		return nil, errors.New("not attached to a container")
	}
	v, err := b.container.Create(&kv.KV{})
	if err != nil {
		return nil, fmt.Errorf("the kv module's bindings: %w", err)
	}
	s, ok := v.(*kv.KV)
	if !ok || s == nil {
		return nil, fmt.Errorf("the container made a %T, not a *kv.KV", v)
	}
	b.store = s
	return s, nil
}

// fail logs a failed call, without the key: keys carry user ids and addresses.
func fail(op string, err error) {
	slog.Error("cache: "+op+" failed", "err", err)
}

// do runs f on the store, logging any error or panic (a kv.KV with no database panics) and
// reporting whether f succeeded.
func (b *Backend) do(op string, f func(*kv.KV) error) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			fail(op, fmt.Errorf("the kv store has no database (import kv.Root after sql.Root): %v", r))
			ok = false
		}
	}()
	s, err := b.kv()
	if err == nil {
		err = f(s)
	}
	if err != nil {
		if !missing(err) {
			fail(op, err)
		}
		return false
	}
	return true
}

// text is a stored value as the string CacheBackend deals in. Values written here are strings.
// IncrBy writes JSON numbers, which come back as float64.
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

func missing(err error) bool {
	return errors.Is(err, kv.ErrKeyNotFound) || errors.Is(err, kv.ErrKeyExpired)
}

// ttls is CacheBackend's ttl as kv's: none (no expiry) for ttl <= 0, as MemoryBackend.
func ttls(ttl time.Duration) []time.Duration {
	if ttl <= 0 {
		return nil
	}
	return []time.Duration{ttl}
}

func (b *Backend) Get(key string) (string, bool) {
	var v any
	if !b.do("get", func(s *kv.KV) (err error) { v, err = s.Get(key); return }) {
		return "", false
	}
	return text(v), true
}

func (b *Backend) Set(key, value string, ttl time.Duration) {
	b.do("set", func(s *kv.KV) error { return s.Set(key, value, ttls(ttl)...) })
}

func (b *Backend) Del(key string) {
	b.do("del", func(s *kv.KV) error { _, err := s.Del(key); return err })
}

func (b *Backend) Setnx(key, value string, ttl time.Duration) bool {
	var set bool
	return b.do("setnx", func(s *kv.KV) (err error) { set, err = s.SetNX(key, value, ttls(ttl)...); return }) && set
}

func (b *Backend) Getset(key, value string, ttl time.Duration) string {
	var prev any
	if !b.do("getset", func(s *kv.KV) (err error) { prev, err = s.GetSet(key, value, ttls(ttl)...); return }) {
		return ""
	}
	return text(prev)
}

// Incr adds one, as MemoryBackend: a missing or expired key becomes 1 with no expiry, and a
// live key keeps its expiry. A value that isn't an integer starts again at 1 with no expiry,
// as MemoryBackend does, where kv would refuse it.
func (b *Backend) Incr(key string) int64 {
	var n int64
	ok := b.do("incr", func(s *kv.KV) error {
		var err error
		if n, err = s.Incr(key); err == nil {
			return nil
		}
		v, gerr := s.Get(key)
		if gerr != nil {
			return err
		}
		if _, perr := strconv.ParseInt(text(v), 10, 64); perr == nil {
			return err
		}
		n = 1
		return s.Set(key, "1")
	})
	if !ok {
		return 0
	}
	return n
}

// TTL is the key's remaining lifetime, or 0 when it is missing, expired or has no expiry
// (kv's -2 and -1). Whole seconds.
func (b *Backend) TTL(key string) time.Duration {
	var n int64
	if !b.do("ttl", func(s *kv.KV) (err error) { n, err = s.TTL(key); return }) || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}
