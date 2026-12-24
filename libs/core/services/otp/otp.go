// Package otp ports ntx-packages/libs/core/src/services/otp.service.ts.
// OtpService creates and verifies short-lived OTP codes via a CacheBackend.
package otp

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thescaffold/gox-packages/libs/core/security"
	"github.com/thescaffold/gox-packages/libs/core/services"
	"github.com/thescaffold/gox-packages/libs/core/utils"
)

// OTP is the persisted record. Mirrors the TS otp object shape.
type OTP struct {
	Value      string `json:"value"`
	Owner      string `json:"owner"`
	Type       string `json:"type"`
	UserID     string `json:"userId"`
	Hashed     string `json:"hashed"`
	Source     string `json:"source"`
	IsRegister bool   `json:"isRegister"`
	IsReset    bool   `json:"isReset"`
	// Misses counts wrong guesses; at MaxMisses the code is spent.
	Misses int `json:"misses,omitempty"`
	// Expires is when the code lapses, so a miss doesn't extend it.
	Expires time.Time `json:"expires,omitempty"`
}

// MaxMisses is how many wrong guesses a code takes before it is spent. A
// 6-digit code is otherwise guessable within its lifetime: nothing else
// limits the routes that check one (sign-up and reset verification).
const MaxMisses = 5

var (
	// ErrNotFound is a code that was never issued, has expired, or was spent.
	ErrNotFound = errors.New("otp not found")
	// ErrMismatch is a wrong guess at a live code.
	ErrMismatch = errors.New("otp mismatch")
)

// Service generates and verifies OTPs.
type Service struct {
	cache  services.CacheBackend
	expiry time.Duration
}

// New constructs an OtpService. expiry defaults to 7 minutes when zero.
func New(cache services.CacheBackend, expiry time.Duration) *Service {
	if expiry <= 0 {
		expiry = 7 * time.Minute
	}
	return &Service{cache: cache, expiry: expiry}
}

// Initiate creates (or returns the existing) OTP for the given user/owner pair.
// Mirrors TS OtpService.initiate(). The sendEvent flag is the caller's
// responsibility — Go doesn't dispatch a notification message here; pair this
// with a notification publisher if needed.
func (s *Service) Initiate(otpType, userID, owner, source string) *OTP {
	key := fmt.Sprintf("ntx:identity:%s:%s:%s:%s", source, otpType, userID, owner)

	if existing, ok := s.cache.Get(key); ok {
		var out OTP
		if err := json.Unmarshal([]byte(existing), &out); err == nil {
			return &out
		}
	}

	value := utils.RandomDigits(3) + utils.RandomDigits(3)
	// hashed = toBase64(JSON.stringify({ value, owner, type, userId })) — the
	// field order matches the TS object-literal insertion order exactly.
	hashedJSON, _ := json.Marshal(struct {
		Value  string `json:"value"`
		Owner  string `json:"owner"`
		Type   string `json:"type"`
		UserID string `json:"userId"`
	}{value, owner, otpType, userID})
	hashed := security.ToBase64(string(hashedJSON))
	otp := OTP{
		Expires:    time.Now().Add(s.expiry),
		Value:      value,
		Owner:      owner,
		Type:       otpType,
		UserID:     userID,
		Hashed:     hashed,
		Source:     source,
		IsRegister: source == "register",
		IsReset:    source == "reset",
	}
	bytes, _ := json.Marshal(otp)
	s.cache.Set(key, string(bytes), s.expiry)
	return &otp
}

// Verify compares value against the stored OTP. When clear is true, a matching
// OTP is deleted so it can't be reused. Returns the OTP record on success,
// ErrNotFound when there is none, or ErrMismatch for a wrong value. The
// MaxMisses-th wrong value spends the code, so it can't be guessed.
func (s *Service) Verify(value, otpType, userID, owner, source string, clear bool) (*OTP, error) {
	key := fmt.Sprintf("ntx:identity:%s:%s:%s:%s", source, otpType, userID, owner)
	existing, ok := s.cache.Get(key)
	if !ok {
		return nil, ErrNotFound
	}
	var stored OTP
	if err := json.Unmarshal([]byte(existing), &stored); err != nil {
		return nil, fmt.Errorf("otp corrupted")
	}
	if stored.Value != value {
		s.miss(key, stored)
		return nil, ErrMismatch
	}
	if clear {
		s.cache.Del(key)
	}
	return &stored, nil
}

// miss records a wrong guess, spending the code at MaxMisses. The record keeps
// the time it lapses: a miss never extends it.
func (s *Service) miss(key string, stored OTP) {
	stored.Misses++
	left := s.expiry
	if !stored.Expires.IsZero() {
		left = time.Until(stored.Expires)
	}
	if stored.Misses >= MaxMisses || left <= 0 {
		s.cache.Del(key)
		return
	}
	bytes, _ := json.Marshal(stored)
	s.cache.Set(key, string(bytes), left)
}
