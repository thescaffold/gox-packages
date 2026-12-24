package otp

import (
	"errors"
	"testing"
	"time"

	"github.com/thescaffold/gox-packages/libs/core/services"
)

func TestVerify(t *testing.T) {
	s := New(services.NewMemoryBackend(), time.Minute)
	rec := s.Initiate("email", "u1", "ada@example.test", "register")
	if _, err := s.Verify(rec.Value, "email", "u1", "ada@example.test", "register", false); err != nil {
		t.Fatalf("the right code: %v", err)
	}
	if _, err := s.Verify(rec.Value, "email", "u1", "ada@example.test", "register", true); err != nil {
		t.Fatalf("the right code again, clearing it: %v", err)
	}
	if _, err := s.Verify(rec.Value, "email", "u1", "ada@example.test", "register", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a cleared code: %v, want ErrNotFound", err)
	}
}

// A 6-digit code must not be guessable: the MaxMisses-th wrong guess spends it,
// and the right one no longer works after that.
func TestWrongGuessesSpendTheCode(t *testing.T) {
	s := New(services.NewMemoryBackend(), time.Minute)
	rec := s.Initiate("email", "u1", "ada@example.test", "reset")
	wrong := "000000"
	if rec.Value == wrong {
		wrong = "111111"
	}
	for i := 1; i < MaxMisses; i++ {
		if _, err := s.Verify(wrong, "email", "u1", "ada@example.test", "reset", false); !errors.Is(err, ErrMismatch) {
			t.Fatalf("miss %d: %v, want ErrMismatch", i, err)
		}
	}
	// Still live after MaxMisses-1 misses; a re-send hands out the same record.
	if again := s.Initiate("email", "u1", "ada@example.test", "reset"); again.Value != rec.Value || again.Misses != MaxMisses-1 {
		t.Fatalf("re-send: value %q misses %d", again.Value, again.Misses)
	}
	if _, err := s.Verify(wrong, "email", "u1", "ada@example.test", "reset", false); !errors.Is(err, ErrMismatch) {
		t.Fatalf("last miss: %v", err)
	}
	if _, err := s.Verify(rec.Value, "email", "u1", "ada@example.test", "reset", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the right code after %d misses: %v, want ErrNotFound", MaxMisses, err)
	}
	// A new code can be asked for.
	if fresh := s.Initiate("email", "u1", "ada@example.test", "reset"); fresh.Misses != 0 {
		t.Fatalf("a new code starts with %d misses", fresh.Misses)
	}
}

// A miss keeps the time the code lapses.
func TestAMissDoesNotExtendTheCode(t *testing.T) {
	s := New(services.NewMemoryBackend(), 300*time.Millisecond)
	rec := s.Initiate("email", "u1", "ada@example.test", "register")
	time.Sleep(200 * time.Millisecond)
	_, _ = s.Verify("x", "email", "u1", "ada@example.test", "register", false)
	time.Sleep(150 * time.Millisecond)
	if _, err := s.Verify(rec.Value, "email", "u1", "ada@example.test", "register", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("past its time after a miss: %v, want ErrNotFound", err)
	}
}
