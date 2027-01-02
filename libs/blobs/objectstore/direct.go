package objectstore

import (
	"context"
	"errors"
	"time"
)

// ErrNoDirectURL: the storage behind this store has no URLs of its own (fs,
// Postgres). Fall back to Presign, or to sending the bytes through the host.
var ErrNoDirectURL = errors.New("objectstore: this storage backend has no direct URLs; use Presign or send the bytes through the host")

type directGetter interface {
	PresignGet(ctx context.Context, key string, opts PresignOptions) (string, error)
}

type directPutter interface {
	PresignPut(ctx context.Context, key, contentType string, ttl time.Duration) (string, error)
}

// DirectGet returns a URL a client can read key from without the bytes passing
// through the host (the s3 driver), or ErrNoDirectURL. A store confined with
// ForWorkspace signs only its own workspace's keys.
func DirectGet(ctx context.Context, s ObjectStore, key string, opts PresignOptions) (string, error) {
	if c, ok := s.(*scoped); ok {
		if err := c.key(key); err != nil {
			return "", err
		}
		return DirectGet(ctx, c.base, key, opts)
	}
	if d, ok := s.(directGetter); ok {
		return d.PresignGet(ctx, key, opts)
	}
	return "", ErrNoDirectURL
}

// DirectPut is DirectGet for sending: the URL accepts one PUT with exactly the
// given Content-Type.
func DirectPut(ctx context.Context, s ObjectStore, key, contentType string, ttl time.Duration) (string, error) {
	if c, ok := s.(*scoped); ok {
		if err := c.key(key); err != nil {
			return "", err
		}
		return DirectPut(ctx, c.base, key, contentType, ttl)
	}
	if d, ok := s.(directPutter); ok {
		return d.PresignPut(ctx, key, contentType, ttl)
	}
	return "", ErrNoDirectURL
}
