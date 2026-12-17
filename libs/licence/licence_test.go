package licence

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var origine = Policy{Product: "Origine", Edition: "private", Tiers: []string{"business", "enterprise", "reseller"}}
var envelope = Policy{Product: "Envelope", Edition: "envelope-private", Tiers: []string{"standard", "enterprise", "reseller"}}

func key(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func TestSignVerifyAndStates(t *testing.T) {
	pub, priv := key(t)
	issued := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	l := Licence{ID: "lic-1", Customer: "Acme", Edition: "private", Tier: "business", Seats: 25, IssuedAt: issued, ExpiresAt: issued.AddDate(1, 0, 0)}
	file, err := origine.Sign(l, priv)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(file), "# Origine licence lic-1 for Acme: business, 25 seats, until 1 November 2027\n-----BEGIN ORIGINE LICENCE-----") {
		t.Fatalf("file %s", file)
	}
	got, err := origine.Verify(append([]byte("whatever the customer wrote above it\n"), file...), pub)
	if err != nil || got != l {
		t.Fatalf("verify: %+v %v", got, err)
	}
	tampered := bytes.Replace(file, []byte("."), []byte("x."), 1)
	if _, err := origine.Verify(tampered, pub); err == nil {
		t.Fatal("a changed payload verified")
	}
	other, _ := key(t)
	if _, err := origine.Verify(file, other); !errors.Is(err, ErrSignature) {
		t.Fatalf("another key: %v", err)
	}
	if _, err := origine.Verify([]byte("seats: 1000"), pub); !errors.Is(err, ErrMalformed) {
		t.Fatalf("garbage: %v", err)
	}
	for at, want := range map[time.Time]State{
		issued: Valid, l.ExpiresAt.Add(-time.Second): Valid, l.ExpiresAt: Grace,
		l.ExpiresAt.Add(GracePeriod - time.Second): Grace, l.ExpiresAt.Add(GracePeriod): ReadOnly,
	} {
		if s := l.At(at); s != want {
			t.Errorf("at %s: %s, want %s", at, s, want)
		}
	}
	for name, bad := range map[string]Licence{
		"no customer":   {ID: "x", Edition: "private", Tier: "business", Seats: 1, IssuedAt: issued, ExpiresAt: issued.Add(time.Hour)},
		"cloud edition": {ID: "x", Customer: "A", Edition: "cloud", Tier: "business", Seats: 1, IssuedAt: issued, ExpiresAt: issued.Add(time.Hour)},
		"team tier":     {ID: "x", Customer: "A", Edition: "private", Tier: "team", Seats: 1, IssuedAt: issued, ExpiresAt: issued.Add(time.Hour)},
		"no seats":      {ID: "x", Customer: "A", Edition: "private", Tier: "business", IssuedAt: issued, ExpiresAt: issued.Add(time.Hour)},
		"customers < 0": {ID: "x", Customer: "A", Edition: "private", Tier: "reseller", Seats: 1, Customers: -1, IssuedAt: issued, ExpiresAt: issued.Add(time.Hour)},
		"backwards":     {ID: "x", Customer: "A", Edition: "private", Tier: "business", Seats: 1, IssuedAt: issued, ExpiresAt: issued},
	} {
		if _, err := origine.Sign(bad, priv); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
}

// Each product reads only its own licences: another product's armour, edition or tier is refused
// even when the same key signed it.
func TestPoliciesKeepProductsApart(t *testing.T) {
	pub, priv := key(t)
	now := time.Now().UTC().Truncate(time.Second)
	l := Licence{ID: "lic-2", Customer: "Northwind", Edition: "envelope-private", Tier: "reseller", Seats: 200, Customers: 12, IssuedAt: now, ExpiresAt: now.AddDate(1, 0, 0)}
	file, err := envelope.Sign(l, priv)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(file), "# Envelope licence lic-2 for Northwind: reseller, 200 seats, 12 customers, until") ||
		!strings.Contains(string(file), "-----BEGIN ENVELOPE LICENCE-----") {
		t.Fatalf("file %s", file)
	}
	if got, err := envelope.VerifyWith(file, []ed25519.PublicKey{pub}); err != nil || got.Customers != 12 {
		t.Fatalf("envelope: %+v %v", got, err)
	}
	if _, err := origine.Verify(file, pub); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Origine read Envelope's licence: %v", err)
	}
	// the same payload in Origine's armour: still Envelope's edition, refused
	relabelled := strings.ReplaceAll(string(file), "ENVELOPE LICENCE", "ORIGINE LICENCE")
	if _, err := origine.Verify([]byte(relabelled), pub); err == nil || errors.Is(err, ErrSignature) {
		t.Fatalf("Origine accepted Envelope's edition: %v", err)
	}
	if _, err := envelope.Sign(Licence{ID: "x", Customer: "A", Edition: "envelope-private", Tier: "business", Seats: 1, IssuedAt: now, ExpiresAt: now.Add(time.Hour)}, priv); err == nil ||
		!strings.Contains(err.Error(), "standard, enterprise or reseller") {
		t.Fatalf("Origine's tier on Envelope: %v", err)
	}
}

// A licence signed before Customers existed (Origine's, until this move) still verifies, with no
// customer limit.
func TestLicencesWithoutCustomersStillVerify(t *testing.T) {
	pub, priv := key(t)
	now := time.Now().UTC().Truncate(time.Second)
	old := struct {
		ID        string    `json:"id"`
		Customer  string    `json:"customer"`
		Edition   string    `json:"edition"`
		Tier      string    `json:"tier"`
		Seats     int64     `json:"seats"`
		IssuedAt  time.Time `json:"issuedAt"`
		ExpiresAt time.Time `json:"expiresAt"`
	}{"lic-old", "Acme", "private", "enterprise", 40, now, now.AddDate(1, 0, 0)}
	payload, _ := json.Marshal(old)
	enc := base64.RawURLEncoding
	file := "-----BEGIN ORIGINE LICENCE-----\n" + enc.EncodeToString(payload) + "." + enc.EncodeToString(ed25519.Sign(priv, payload)) + "\n-----END ORIGINE LICENCE-----\n"
	got, err := origine.Verify([]byte(file), pub)
	if err != nil || got.Seats != 40 || got.Customers != 0 {
		t.Fatalf("old licence: %+v %v", got, err)
	}
}

// VerifyWith tries every key (rotation) and stops at a licence that is wrong in itself.
func TestVerifyWithAndTrusted(t *testing.T) {
	pubA, _ := key(t)
	pubB, privB := key(t)
	now := time.Now().UTC().Truncate(time.Second)
	l := Licence{ID: "lic-3", Customer: "Acme", Edition: "envelope-private", Tier: "standard", Seats: 5, IssuedAt: now, ExpiresAt: now.AddDate(0, 1, 0)}
	file, _ := envelope.Sign(l, privB)
	if _, err := envelope.VerifyWith(file, []ed25519.PublicKey{pubA, pubB}); err != nil {
		t.Fatalf("second key: %v", err)
	}
	if _, err := envelope.VerifyWith(file, []ed25519.PublicKey{pubA}); !errors.Is(err, ErrSignature) {
		t.Fatalf("untrusted: %v", err)
	}
	if _, err := envelope.VerifyWith(file, nil); !errors.Is(err, ErrSignature) {
		t.Fatalf("no keys: %v", err)
	}
	if _, err := envelope.SignWith(context.Background(), l, Trusted{Signer: KeySigner(privB), Keys: []ed25519.PublicKey{pubA}}); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("an untrusted signer signed: %v", err)
	}
	if _, err := envelope.SignWith(context.Background(), l, Trusted{Signer: KeySigner(privB), Keys: []ed25519.PublicKey{pubA, pubB}}); err != nil {
		t.Fatalf("a trusted signer: %v", err)
	}
	if _, err := KeySigner([]byte("short")).Sign(context.Background(), []byte("x")); err == nil {
		t.Fatal("a short key signed")
	}
}

func TestParsePublicKeys(t *testing.T) {
	pub, _ := key(t)
	std := base64.StdEncoding.EncodeToString(pub)
	url := base64.RawURLEncoding.EncodeToString(pub)
	keys, err := ParsePublicKeys([]string{std, " " + url + " "})
	if err != nil || len(keys) != 2 || !keys[0].Equal(pub) || !keys[1].Equal(pub) {
		t.Fatalf("%v %v", keys, err)
	}
	if _, err := ParsePublicKeys([]string{std, "nope"}); err == nil || !strings.Contains(err.Error(), "key 2") {
		t.Fatalf("a bad key: %v", err)
	}
}
