package chatctx

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
)

func TestNormalizeAndValidation(t *testing.T) {
	t.Parallel()

	valid := []struct {
		in   string
		want string
	}{
		{"", DefaultID},
		{"   ", DefaultID},
		{"default", DefaultID},
		{"c_a1b2c3d4e5f6", "c_a1b2c3d4e5f6"},
		{"  chat-01.v2:alpha  ", "chat-01.v2:alpha"},
	}
	for _, tc := range valid {
		got, err := Normalize(tc.in)
		if err != nil {
			t.Errorf("Normalize(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"..",
		".",
		"foo/../bar",
		"foo/bar",
		`foo\bar`,
		"bad space",
		"bad\nline",
		strings.Repeat("a", MaxIDBytes+1),
	}
	for _, raw := range invalid {
		if got, err := Normalize(raw); !errors.Is(err, ErrInvalidID) {
			t.Errorf("Normalize(%q) = (%q, %v), want ErrInvalidID", raw, got, err)
		}
	}
}

func TestNewIDShortFormatAndUniqueness(t *testing.T) {
	t.Parallel()

	re := regexp.MustCompile(`^c_[0-9a-f]{12}$`)
	seen := make(map[string]struct{}, 500)
	for i := 0; i < 500; i++ {
		id := NewID()
		if !re.MatchString(id) {
			t.Fatalf("NewID() = %q, want match %s", id, re.String())
		}
		if len(id) != 14 {
			t.Fatalf("len(NewID()) = %d, want 14", len(id))
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate NewID() %q generated", id)
		}
		seen[id] = struct{}{}
	}
}

func TestContextHelpersAndStorageKey(t *testing.T) {
	t.Parallel()

	if got := FromContext(context.Background()); got != DefaultID {
		t.Fatalf("FromContext(empty) = %q, want %q", got, DefaultID)
	}
	if IsExplicit(context.Background()) {
		t.Fatal("empty context must not be explicit")
	}

	ctx := WithMinted(WithID(context.Background(), "c_1234567890ab"), true)
	if got := FromContext(ctx); got != "c_1234567890ab" {
		t.Fatalf("FromContext = %q, want c_1234567890ab", got)
	}
	if !IsExplicit(ctx) || !IsMinted(ctx) {
		t.Fatal("expected IsExplicit=true and IsMinted=true")
	}

	k1 := StorageKey("chat:a/1")
	k2 := StorageKey("chat:a_1")
	if k1 == k2 {
		t.Fatalf("distinct chat IDs produced identical StorageKey %q", k1)
	}
	if strings.ContainsAny(k1, `/\:.`) {
		t.Fatalf("StorageKey %q contains unsafe path chars", k1)
	}
}
