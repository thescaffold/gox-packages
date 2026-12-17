package transit

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/kms"

	"github.com/thescaffold/gox-packages/libs/licence"
)

// transitWith is an OpenBao transit engine holding one ed25519 key "licence" with the given
// versions (the newest signs), or an aes key when aes is set.
func transitWith(t *testing.T, aes bool, versions ...ed25519.PrivateKey) *kms.Transit {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		switch {
		case path == "transit/keys/licence" && aes:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"name": "licence", "type": "aes256-gcm96", "latest_version": 1,
				"keys": map[string]any{"1": 1700000000}}})
		case path == "transit/keys/licence":
			keys := map[string]any{}
			for i, k := range versions {
				keys[fmt.Sprint(i+1)] = map[string]any{"public_key": base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey))}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"name": "licence", "type": "ed25519", "latest_version": len(versions), "keys": keys}})
		case path == "transit/sign/licence":
			var body struct{ Input string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			in, _ := base64.StdEncoding.DecodeString(body.Input)
			v := len(versions)
			sig := ed25519.Sign(versions[v-1], in)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"signature": fmt.Sprintf("vault:v%d:%s", v, base64.StdEncoding.EncodeToString(sig))}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[]}`))
		}
	}))
	t.Cleanup(srv.Close)
	tr, err := kms.NewTransit(kms.TransitConfig{Address: srv.URL, Key: "licence", Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

var policy = licence.Policy{Product: "Origine", Edition: "private", Tiers: []string{"business", "enterprise", "reseller"}}

func sample() licence.Licence {
	now := time.Now().UTC().Truncate(time.Second)
	return licence.Licence{ID: "lic-1", Customer: "Acme", Edition: "private", Tier: "business", Seats: 25, IssuedAt: now, ExpiresAt: now.AddDate(1, 0, 0)}
}

func TestSigner(t *testing.T) {
	ctx := context.Background()
	pub1, k1 := newKey(t)
	pub2, k2 := newKey(t)

	t.Run("a licence signed in transit verifies with the trusted key", func(t *testing.T) {
		s := Signer{Transit: transitWith(t, false, k1), Trusted: []ed25519.PublicKey{pub1}}
		file, err := policy.SignWith(ctx, sample(), s)
		if err != nil {
			t.Fatal(err)
		}
		l, err := policy.VerifyWith(file, []ed25519.PublicKey{pub2, pub1})
		if err != nil || l.ID != "lic-1" || l.Seats != 25 {
			t.Fatalf("verify: %+v %v", l, err)
		}
		if _, err := policy.VerifyWith(file, []ed25519.PublicKey{pub2}); !errors.Is(err, licence.ErrSignature) {
			t.Fatalf("another key verified it: %v", err)
		}
	})

	t.Run("a key no release trusts signs nothing", func(t *testing.T) {
		s := Signer{Transit: transitWith(t, false, k2), Trusted: []ed25519.PublicKey{pub1}}
		if _, err := policy.SignWith(ctx, sample(), s); !errors.Is(err, licence.ErrUntrustedKey) {
			t.Fatalf("untrusted key: %v", err)
		}
		// rotated in transit to a version the release doesn't have yet
		s = Signer{Transit: transitWith(t, false, k1, k2), Trusted: []ed25519.PublicKey{pub1}}
		if _, err := policy.SignWith(ctx, sample(), s); !errors.Is(err, licence.ErrUntrustedKey) {
			t.Fatalf("a rotated key: %v", err)
		}
		// with no trusted keys nothing is signed
		s = Signer{Transit: transitWith(t, false, k1)}
		if _, err := policy.SignWith(ctx, sample(), s); !errors.Is(err, licence.ErrUntrustedKey) {
			t.Fatalf("no trusted keys: %v", err)
		}
	})

	t.Run("the transit key's public halves", func(t *testing.T) {
		keys, err := PublicKeys(ctx, transitWith(t, false, k1, k2))
		if err != nil || len(keys) != 2 || !keys[1].Equal(pub1) || !keys[2].Equal(pub2) {
			t.Fatalf("public keys: %v %v", keys, err)
		}
		if _, err := PublicKeys(ctx, transitWith(t, true)); err == nil {
			t.Fatal("an aes key gave public keys")
		}
	})
}
