// Package transit signs licences through OpenBao's (or Vault's) transit engine, with an ed25519
// key that never leaves it (scaffold kms). It is its own module, so a product that signs with a
// key of its own does not build against kms.
package transit

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/thescaffold/gox-packages/libs/kms"

	"github.com/thescaffold/gox-packages/libs/licence"
)

// Signer signs through transit. Every signature is checked against Trusted before it's returned,
// so a wrong key name, a key rotated to a version no release trusts yet, or a key that isn't
// ed25519 is refused (licence.ErrUntrustedKey) instead of making a licence no install accepts.
type Signer struct {
	Transit *kms.Transit
	// Trusted are the public keys a signature must verify with: the product's built-in keys.
	Trusted []ed25519.PublicKey
}

func (s Signer) Sign(ctx context.Context, payload []byte) ([]byte, error) {
	if s.Transit == nil {
		return nil, errors.New("licence: no transit signer")
	}
	sig, err := s.Transit.Sign(ctx, payload)
	if err != nil {
		return nil, err
	}
	if len(sig.Bytes) == ed25519.SignatureSize {
		for _, k := range s.Trusted {
			if ed25519.Verify(k, payload, sig.Bytes) {
				return sig.Bytes, nil
			}
		}
	}
	return nil, fmt.Errorf("%w (transit key version %d)", licence.ErrUntrustedKey, sig.Version)
}

// PublicKeys are the transit key's public halves by version, for building into a release. A key
// that isn't ed25519 is an error.
func PublicKeys(ctx context.Context, t *kms.Transit) (map[int]ed25519.PublicKey, error) {
	k, err := t.SigningKey(ctx)
	if err != nil {
		return nil, err
	}
	if k.Type != "ed25519" {
		return nil, fmt.Errorf("licence: the transit key %s is %s, not ed25519", k.Name, k.Type)
	}
	out := map[int]ed25519.PublicKey{}
	for v, s := range k.PublicKeys {
		raw, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("licence: the transit key %s version %d has no Ed25519 public key", k.Name, v)
		}
		out[v] = ed25519.PublicKey(raw)
	}
	return out, nil
}
