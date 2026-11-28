package kms

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeSigner is transit's signing API for ed25519 keys at "transit", with real
// ed25519 keys per version.
type fakeSigner struct {
	mu   sync.Mutex
	keys map[string][]ed25519.PrivateKey // name → versions
	aes  map[string]bool                 // symmetric keys (no public key)
}

func newFakeSigner(t *testing.T) (*fakeSigner, *httptest.Server) {
	f := &fakeSigner{keys: map[string][]ed25519.PrivateKey{}, aes: map[string]bool{"wrapping": true}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeSigner) rotate(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, k, _ := ed25519.GenerateKey(rand.Reader)
	f.keys[name] = append(f.keys[name], k)
}

func (f *fakeSigner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	if r.Header.Get("X-Vault-Token") != "root" {
		reply(http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if len(parts) != 3 || parts[0] != "transit" {
		reply(http.StatusNotFound, map[string]any{"errors": []string{}})
		return
	}
	op, name := parts[1], parts[2]
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	versions := f.keys[name]
	switch {
	case op == "keys" && r.Method == http.MethodPost:
		if body["type"] != "ed25519" || body["exportable"] != false || body["allow_plaintext_backup"] != false {
			reply(http.StatusBadRequest, map[string]any{"errors": []string{fmt.Sprintf("unexpected create %v", body)}})
			return
		}
		_, k, _ := ed25519.GenerateKey(rand.Reader)
		f.keys[name] = []ed25519.PrivateKey{k}
		reply(http.StatusNoContent, nil)
	case op == "keys" && f.aes[name]:
		reply(http.StatusOK, map[string]any{"data": map[string]any{"name": name, "type": "aes256-gcm96", "latest_version": 1,
			"keys": map[string]any{"1": 1700000000}}})
	case op == "keys":
		if len(versions) == 0 {
			reply(http.StatusNotFound, map[string]any{"errors": []string{}})
			return
		}
		keys := map[string]any{}
		for i, k := range versions {
			keys[strconv.Itoa(i+1)] = map[string]any{"public_key": base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey)), "name": "ed25519"}
		}
		reply(http.StatusOK, map[string]any{"data": map[string]any{"name": name, "type": "ed25519", "latest_version": len(versions), "exportable": false, "keys": keys}})
	case op == "sign":
		if len(versions) == 0 {
			reply(http.StatusBadRequest, map[string]any{"errors": []string{"signing key not found"}})
			return
		}
		in, err := base64.StdEncoding.DecodeString(fmt.Sprint(body["input"]))
		if err != nil {
			reply(http.StatusBadRequest, map[string]any{"errors": []string{"unable to decode input as base64"}})
			return
		}
		v := len(versions)
		sig := ed25519.Sign(versions[v-1], in)
		reply(http.StatusOK, map[string]any{"data": map[string]any{"signature": fmt.Sprintf("vault:v%d:%s", v, base64.StdEncoding.EncodeToString(sig)), "key_version": v}})
	default:
		reply(http.StatusNotFound, map[string]any{"errors": []string{}})
	}
}

func publicKey(t *testing.T, k SigningKey, v int) ed25519.PublicKey {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(k.PublicKeys[v])
	if err != nil || len(raw) != ed25519.PublicKeySize {
		t.Fatalf("version %d's public key %q: %v", v, k.PublicKeys[v], err)
	}
	return raw
}

func TestTransitSign(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeSigner(t)
	tr, err := NewTransit(TransitConfig{Address: srv.URL, Key: "licence", Token: "root"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := tr.SigningKey(ctx); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("a missing key: %v", err)
	}
	if _, err := tr.Sign(ctx, []byte("x")); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("sign with a missing key: %v", err)
	}
	k, err := tr.CreateSigningKey(ctx, "ed25519")
	if err != nil || k.Type != "ed25519" || k.LatestVersion != 1 || k.Exportable {
		t.Fatalf("create: %+v %v", k, err)
	}
	if _, err := tr.CreateSigningKey(ctx, "ed25519"); !errors.Is(err, ErrConfig) {
		t.Fatalf("creating over an existing key: %v", err)
	}

	msg := []byte(`{"id":"lic-1"}`)
	sig, err := tr.Sign(ctx, msg)
	if err != nil || sig.Version != 1 {
		t.Fatalf("sign: %+v %v", sig, err)
	}
	if !ed25519.Verify(publicKey(t, k, 1), msg, sig.Bytes) {
		t.Fatal("the signature does not verify with the key's public half")
	}

	f.rotate("licence")
	sig2, err := tr.Sign(ctx, msg)
	if err != nil || sig2.Version != 2 {
		t.Fatalf("sign after rotation: %+v %v", sig2, err)
	}
	k2, err := tr.SigningKey(ctx)
	if err != nil || k2.LatestVersion != 2 || fmt.Sprint(k2.Versions()) != "[1 2]" {
		t.Fatalf("key after rotation: %+v %v", k2, err)
	}
	if !ed25519.Verify(publicKey(t, k2, 2), msg, sig2.Bytes) || ed25519.Verify(publicKey(t, k2, 1), msg, sig2.Bytes) {
		t.Fatal("version 2's signature verifies with the wrong version")
	}

	wrapping, _ := NewTransit(TransitConfig{Address: srv.URL, Key: "wrapping", Token: "root"})
	if _, err := wrapping.SigningKey(ctx); !errors.Is(err, ErrConfig) {
		t.Fatalf("a symmetric key as a signing key: %v", err)
	}
	if _, err := wrapping.CreateSigningKey(ctx, "ed25519"); !errors.Is(err, ErrConfig) {
		t.Fatalf("creating over a symmetric key: %v", err)
	}
	denied, _ := NewTransit(TransitConfig{Address: srv.URL, Key: "licence", Token: "nope"})
	if _, err := denied.Sign(ctx, msg); !errors.Is(err, ErrDenied) {
		t.Fatalf("a wrong token: %v", err)
	}
	if _, err := tr.CreateSigningKey(ctx, "bad/type"); !errors.Is(err, ErrConfig) {
		t.Fatalf("a bad type: %v", err)
	}
}

func TestParseTransitSignature(t *testing.T) {
	for in, ok := range map[string]bool{"vault:v1:AAEC": true, "vault:v0:AAEC": false, "vault:v1:": false, "v1:AAEC": false, "vault:vx:AAEC": false, "vault:v2:%%%": false} {
		if _, _, err := parseTransitSignature(in); (err == nil) != ok {
			t.Fatalf("%q: %v", in, err)
		}
	}
}

// Against a real OpenBao or Vault, with the integration test's settings.
func TestTransitSignIntegration(t *testing.T) {
	addr, root := os.Getenv("KMS_TEST_TRANSIT_ADDR"), os.Getenv("KMS_TEST_TRANSIT_TOKEN")
	if addr == "" || root == "" {
		t.Skip("set KMS_TEST_TRANSIT_ADDR and KMS_TEST_TRANSIT_TOKEN to run against OpenBao or Vault")
	}
	ctx := context.Background()
	mount := fmt.Sprintf("kms-sign-test-%d", os.Getpid())
	call := func(method, path string, body any) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, strings.TrimRight(addr, "/")+"/v1/"+path, bytes.NewReader(b))
		req.Header.Set("X-Vault-Token", root)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode >= 300 {
			t.Fatalf("%s %s: %d", method, path, res.StatusCode)
		}
	}
	call(http.MethodPost, "sys/mounts/"+mount, map[string]any{"type": "transit"})
	t.Cleanup(func() { call(http.MethodDelete, "sys/mounts/"+mount, nil) })
	call(http.MethodPost, mount+"/keys/wrapping", map[string]any{"derived": true})

	tr, err := NewTransit(TransitConfig{Address: addr, Mount: mount, Key: "licence", Token: root})
	if err != nil {
		t.Fatal(err)
	}
	k, err := tr.CreateSigningKey(ctx, "ed25519")
	if err != nil || k.Exportable || k.LatestVersion != 1 {
		t.Fatalf("create: %+v %v", k, err)
	}
	if _, err := tr.CreateSigningKey(ctx, "ed25519"); !errors.Is(err, ErrConfig) {
		t.Fatalf("creating over it: %v", err)
	}
	msg := []byte("a licence payload")
	sig, err := tr.Sign(ctx, msg)
	if err != nil || !ed25519.Verify(publicKey(t, k, 1), msg, sig.Bytes) {
		t.Fatalf("sign: %+v %v", sig, err)
	}
	call(http.MethodPost, mount+"/keys/licence/rotate", map[string]any{})
	sig2, err := tr.Sign(ctx, msg)
	k2, _ := tr.SigningKey(ctx)
	if err != nil || sig2.Version != 2 || !ed25519.Verify(publicKey(t, k2, 2), msg, sig2.Bytes) {
		t.Fatalf("after rotation: %+v %v", sig2, err)
	}
	wrapping, _ := NewTransit(TransitConfig{Address: addr, Mount: mount, Key: "wrapping", Token: root})
	if _, err := wrapping.SigningKey(ctx); !errors.Is(err, ErrConfig) {
		t.Fatalf("the wrapping key as a signing key: %v", err)
	}
	// the key can't be read out
	req, _ := http.NewRequest(http.MethodGet, strings.TrimRight(addr, "/")+"/v1/"+mount+"/export/signing-key/licence", nil)
	req.Header.Set("X-Vault-Token", root)
	if res, err := http.DefaultClient.Do(req); err == nil {
		defer res.Body.Close()
		if res.StatusCode < 400 {
			t.Fatalf("the signing key was exported: HTTP %d", res.StatusCode)
		}
	}
}
