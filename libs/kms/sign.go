package kms

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Signing with a transit key: the private key never leaves the server, and the
// caller gets a signature and the key's public halves. It uses its own key, an
// asymmetric one (ed25519, ecdsa-p256 and the rest), named in its own
// TransitConfig. The derived-key rule of Wrap is about encryption and does not
// apply here.
//
// Policy: update on <mount>/sign/<key>; read on <mount>/keys/<key>; and for
// CreateSigningKey, update on <mount>/keys/<key>.

// Signature is a transit signature: the key version that made it, and the raw
// signature (for ed25519, the 64 bytes crypto/ed25519 verifies).
type Signature struct {
	Version int
	Bytes   []byte
}

// SigningKey is an asymmetric transit key's public side.
type SigningKey struct {
	Name          string
	Type          string
	LatestVersion int
	Exportable    bool
	// PublicKeys are each version's public key as transit gives it: for
	// ed25519 the base64 of the raw 32 bytes, for ecdsa and rsa a PEM block.
	PublicKeys map[int]string
}

// Versions are the key's versions, oldest first.
func (k SigningKey) Versions() []int {
	out := make([]int, 0, len(k.PublicKeys))
	for v := range k.PublicKeys {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// Sign signs input with the newest version of the configured key.
func (t *Transit) Sign(ctx context.Context, input []byte) (Signature, error) {
	body := map[string]any{"input": base64.StdEncoding.EncodeToString(input)}
	var out struct {
		Signature  string `json:"signature"`
		KeyVersion int    `json:"key_version"`
	}
	if err := t.do(ctx, "sign", http.MethodPost, t.cfg.Mount+"/sign/"+t.cfg.Key, body, &out); err != nil {
		return Signature{}, err
	}
	v, raw, err := parseTransitSignature(out.Signature)
	if err != nil {
		return Signature{}, &TransitError{Op: "sign", Messages: []string{err.Error()}, kind: ErrUnavailable}
	}
	return Signature{Version: v, Bytes: raw}, nil
}

// parseTransitSignature reads "vault:v<n>:<base64>".
func parseTransitSignature(s string) (int, []byte, error) {
	rest, ok := strings.CutPrefix(s, "vault:v")
	vs, b64, ok2 := strings.Cut(rest, ":")
	v, err := strconv.Atoi(vs)
	if !ok || !ok2 || err != nil || v < 1 {
		return 0, nil, errors.New("the server returned no signature")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 {
		return 0, nil, errors.New("the server returned a signature that is not base64")
	}
	return v, raw, nil
}

// SigningKey reads the configured key's public side; a missing key is
// ErrUnknownKey, and a key with no public keys (a symmetric one) is ErrConfig.
func (t *Transit) SigningKey(ctx context.Context) (SigningKey, error) {
	var out struct {
		Name          string `json:"name"`
		Type          string `json:"type"`
		LatestVersion int    `json:"latest_version"`
		Exportable    bool   `json:"exportable"`
		// a version's entry is an object with public_key for an asymmetric key,
		// and a creation timestamp for a symmetric one
		Keys map[string]json.RawMessage `json:"keys"`
	}
	if err := t.do(ctx, "read key", http.MethodGet, t.cfg.Mount+"/keys/"+t.cfg.Key, nil, &out); err != nil {
		return SigningKey{}, err
	}
	k := SigningKey{Name: out.Name, Type: out.Type, LatestVersion: out.LatestVersion, Exportable: out.Exportable, PublicKeys: map[int]string{}}
	if k.Name == "" {
		k.Name = t.cfg.Key
	}
	for vs, raw := range out.Keys {
		var e struct {
			PublicKey string `json:"public_key"`
		}
		v, err := strconv.Atoi(vs)
		if err != nil || json.Unmarshal(raw, &e) != nil || e.PublicKey == "" {
			continue
		}
		k.PublicKeys[v] = e.PublicKey
	}
	if len(k.PublicKeys) == 0 {
		return k, fmt.Errorf("%w: the transit key %s (%s) has no public key: it is not a signing key", ErrConfig, k.Name, k.Type)
	}
	return k, nil
}

// CreateSigningKey makes the configured key with keyType (for example
// "ed25519"), not exportable and with no plaintext backup, and returns its
// public side. A key of that name that already exists is ErrConfig: creating
// over it would hide which key signs.
func (t *Transit) CreateSigningKey(ctx context.Context, keyType string) (SigningKey, error) {
	if keyType == "" || strings.ContainsAny(keyType, "/:, ?#") {
		return SigningKey{}, fmt.Errorf("%w: the key type %q", ErrConfig, keyType)
	}
	if k, err := t.SigningKey(ctx); err == nil || !errors.Is(err, ErrUnknownKey) {
		if err == nil {
			return k, fmt.Errorf("%w: the transit key %s already exists (%s, version %d)", ErrConfig, k.Name, k.Type, k.LatestVersion)
		}
		if !errors.Is(err, ErrConfig) {
			return SigningKey{}, err
		}
		return SigningKey{}, fmt.Errorf("%w: the transit key %s already exists and is not a signing key", ErrConfig, t.cfg.Key)
	}
	body := map[string]any{"type": keyType, "exportable": false, "allow_plaintext_backup": false}
	if err := t.do(ctx, "create key", http.MethodPost, t.cfg.Mount+"/keys/"+t.cfg.Key, body, nil); err != nil {
		return SigningKey{}, err
	}
	return t.SigningKey(ctx)
}
