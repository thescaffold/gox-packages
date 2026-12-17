// Package licence is a self-hosted edition's licence file, shared by the products that sell one
// (Origine Private Cloud, Envelope private hosting): a payload naming the customer, the edition,
// the tier, the seats, for a reseller the customers, and the expiry, signed with Ed25519. An
// install checks it with the public keys built into its release, offline.
//
// Each product describes its licences with a Policy (its name, its edition and its tiers) and
// keeps its own keys: the built-in public keys, and the private key it signs with. This package
// holds no key.
//
// The file is text:
//
//	# <product> licence <id> for <customer>: <tier>, <seats> seats, until <date>
//	-----BEGIN <PRODUCT> LICENCE-----
//	<base64url of the payload's JSON>.<base64url of the signature over those JSON bytes>
//	-----END <PRODUCT> LICENCE-----
//
// Lines outside the armour (the comment naming the customer) are ignored.
package licence

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// GracePeriod is how long after expiry an install keeps working, with a banner; after it the
// install is read-only (sign-in, browse and export work). Nothing is ever deleted.
const GracePeriod = 30 * 24 * time.Hour

// Licence is what a licence says.
type Licence struct {
	ID       string `json:"id"`
	Customer string `json:"customer"`
	Edition  string `json:"edition"`
	Tier     string `json:"tier"`
	Seats    int64  `json:"seats"`
	// Customers limits a reseller's install to that many customer organisations; 0 sets no limit.
	// Licences signed before the field existed have none, and still verify.
	Customers int64     `json:"customers,omitempty"`
	IssuedAt  time.Time `json:"issuedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

var (
	ErrMalformed = errors.New("not a licence file")
	ErrSignature = errors.New("the licence's signature does not match: it was changed, or not signed with a key this release trusts")
)

// Policy is one product's licences: its name (in the armour and the comment line), the one
// edition its licences are for, and the tiers they may name.
type Policy struct {
	// Product is the product's name, such as "Origine" or "Envelope".
	Product string
	// Edition is the edition every licence names, such as "private" or "envelope-private".
	Edition string
	// Tiers are the tiers a licence may name, such as business, enterprise and reseller.
	Tiers []string
}

func (p Policy) armour() (string, string) {
	name := strings.ToUpper(strings.TrimSpace(p.Product))
	return "-----BEGIN " + name + " LICENCE-----", "-----END " + name + " LICENCE-----"
}

// Validate checks the payload's own fields against the policy.
func (p Policy) Validate(l Licence) error {
	switch {
	case l.ID == "" || strings.TrimSpace(l.Customer) == "":
		return fmt.Errorf("%w: it names no id or customer", ErrMalformed)
	case l.Edition != p.Edition:
		return fmt.Errorf("the licence is for the %q edition, not %q", l.Edition, p.Edition)
	case !p.validTier(l.Tier):
		return fmt.Errorf("the licence names the tier %q (%s)", l.Tier, p.tierList())
	case l.Seats < 1:
		return fmt.Errorf("the licence names %d seats", l.Seats)
	case l.Customers < 0:
		return fmt.Errorf("the licence names %d customers", l.Customers)
	case l.ExpiresAt.IsZero() || !l.ExpiresAt.After(l.IssuedAt):
		return fmt.Errorf("the licence expires before it was issued")
	}
	return nil
}

func (p Policy) validTier(t string) bool {
	for _, x := range p.Tiers {
		if x == t {
			return true
		}
	}
	return false
}

func (p Policy) tierList() string {
	switch len(p.Tiers) {
	case 0:
		return "none allowed"
	case 1:
		return p.Tiers[0]
	}
	return strings.Join(p.Tiers[:len(p.Tiers)-1], ", ") + " or " + p.Tiers[len(p.Tiers)-1]
}

// Sign makes a licence file with a private key in memory.
func (p Policy) Sign(l Licence, key ed25519.PrivateKey) ([]byte, error) {
	return p.SignWith(context.Background(), l, KeySigner(key))
}

// SignWith makes a licence file, signing its payload with s.
func (p Policy) SignWith(ctx context.Context, l Licence, s Signer) ([]byte, error) {
	if err := p.Validate(l); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	sig, err := s.Sign(ctx, payload)
	if err != nil {
		return nil, err
	}
	if len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("licence: the signer returned %d bytes, not an Ed25519 signature", len(sig))
	}
	begin, end := p.armour()
	enc := base64.RawURLEncoding
	var b bytes.Buffer
	fmt.Fprintf(&b, "# %s licence %s for %s: %s, %d seats", p.Product, l.ID, l.Customer, l.Tier, l.Seats)
	if l.Customers > 0 {
		fmt.Fprintf(&b, ", %d customers", l.Customers)
	}
	fmt.Fprintf(&b, ", until %s\n", l.ExpiresAt.UTC().Format("2 January 2006"))
	b.WriteString(begin + "\n")
	b.WriteString(enc.EncodeToString(payload) + "." + enc.EncodeToString(sig) + "\n")
	b.WriteString(end + "\n")
	return b.Bytes(), nil
}

// Verify reads a licence file and checks its signature with key.
func (p Policy) Verify(file []byte, key ed25519.PublicKey) (Licence, error) {
	begin, end := p.armour()
	s := string(file)
	i, j := strings.Index(s, begin), strings.Index(s, end)
	if i < 0 || j < i {
		return Licence{}, fmt.Errorf("%w: no %s licence in it", ErrMalformed, p.Product)
	}
	body := strings.Join(strings.Fields(s[i+len(begin):j]), "")
	pl, sg, ok := strings.Cut(body, ".")
	if !ok {
		return Licence{}, ErrMalformed
	}
	enc := base64.RawURLEncoding
	payload, err1 := enc.DecodeString(pl)
	sig, err2 := enc.DecodeString(sg)
	if err1 != nil || err2 != nil || len(sig) != ed25519.SignatureSize {
		return Licence{}, ErrMalformed
	}
	if len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, payload, sig) {
		return Licence{}, ErrSignature
	}
	var l Licence
	if err := json.Unmarshal(payload, &l); err != nil {
		return Licence{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if err := p.Validate(l); err != nil {
		return Licence{}, err
	}
	return l, nil
}

// VerifyWith checks a licence file against each of keys: the product's built-in keys, which a
// list allows to rotate (a new key is added in a release, and an old one stays until every
// licence it signed has expired).
func (p Policy) VerifyWith(file []byte, keys []ed25519.PublicKey) (Licence, error) {
	var last error = ErrSignature
	for _, k := range keys {
		l, err := p.Verify(file, k)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, ErrSignature) {
			return Licence{}, err
		}
		last = err
	}
	return Licence{}, last
}

// State is where a licence stands at a moment.
type State string

const (
	None     State = "none"     // no licence
	Invalid  State = "invalid"  // a file that does not verify; the administrator is told why
	Valid    State = "valid"    // in force
	Grace    State = "grace"    // expired, within GracePeriod: everything works, with a banner
	ReadOnly State = "readonly" // expired beyond GracePeriod: sign-in, browse and export only
)

// At is the licence's state at t.
func (l Licence) At(t time.Time) State {
	switch {
	case t.Before(l.ExpiresAt):
		return Valid
	case t.Before(l.ExpiresAt.Add(GracePeriod)):
		return Grace
	}
	return ReadOnly
}

// ParsePublicKey reads a base64 (standard or URL) Ed25519 public key.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	return nil, errors.New("not a base64 Ed25519 public key")
}

// ParsePublicKeys reads a list of keys, such as a release's built-in ones. A key that does not
// parse is an error naming it, so a broken list fails at boot instead of trusting fewer keys.
func ParsePublicKeys(list []string) ([]ed25519.PublicKey, error) {
	out := make([]ed25519.PublicKey, 0, len(list))
	for i, s := range list {
		k, err := ParsePublicKey(s)
		if err != nil {
			return nil, fmt.Errorf("licence: key %d: %w", i+1, err)
		}
		out = append(out, k)
	}
	return out, nil
}

// A Signer signs a licence's payload with Ed25519. Its private key never leaves it.
type Signer interface {
	// Sign returns the Ed25519 signature over payload.
	Sign(ctx context.Context, payload []byte) ([]byte, error)
}

// KeySigner signs with a private key in memory: a key the product keeps encrypted and opens to
// sign, an offline spare key, tests.
type KeySigner ed25519.PrivateKey

func (k KeySigner) Sign(_ context.Context, payload []byte) ([]byte, error) {
	if len(k) != ed25519.PrivateKeySize {
		return nil, errors.New("licence: not an Ed25519 private key")
	}
	return ed25519.Sign(ed25519.PrivateKey(k), payload), nil
}

// Trusted wraps a Signer so a signature is returned only if one of keys verifies it: a
// signature no install accepts (a wrong key, a key rotated to a version no release trusts yet)
// is refused with ErrUntrustedKey instead of making a licence that fails at the customer's.
type Trusted struct {
	Signer Signer
	Keys   []ed25519.PublicKey
}

// ErrUntrustedKey: the signer signed, but no trusted key verifies the signature.
var ErrUntrustedKey = errors.New("licence: the signing key is not one this release trusts")

func (t Trusted) Sign(ctx context.Context, payload []byte) ([]byte, error) {
	if t.Signer == nil {
		return nil, errors.New("licence: no signer")
	}
	sig, err := t.Signer.Sign(ctx, payload)
	if err != nil {
		return nil, err
	}
	if len(sig) == ed25519.SignatureSize {
		for _, k := range t.Keys {
			if ed25519.Verify(k, payload, sig) {
				return sig, nil
			}
		}
	}
	return nil, ErrUntrustedKey
}
