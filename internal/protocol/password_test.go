package protocol

import (
	"errors"
	"strings"
	"testing"
)

// TestHashedPasswordVectors checks the hash against known camera values.
func TestHashedPasswordVectors(t *testing.T) {
	tests := map[string]string{
		"8888":        "\t9e8040834b3a",
		"":            "\t0",
		"Esn8110!@#$": "\ta922206711a3",
		"admin":       "\t355762e276c5",
		"123456":      "\t9dd9ecfba905",
	}
	for pwd, want := range tests {
		if got := HashedPassword(pwd); got != want {
			t.Errorf("HashedPassword(%q) = %q, want %q", pwd, got, want)
		}
	}
}

// TestPasswordFieldPadding checks the NUL padded 16-byte layout.
func TestPasswordFieldPadding(t *testing.T) {
	f, err := PasswordField("8888", true)
	if err != nil {
		t.Fatal(err)
	}
	want := "09396538303430383334623361000000"
	if got := hexOf(f[:]); got != want {
		t.Errorf("hashed field = %s, want %s", got, want)
	}
	f, _ = PasswordField("", true)
	if got := hexOf(f[:]); got != "09300000000000000000000000000000" {
		t.Errorf("empty hashed field = %s", got)
	}
	f, _ = PasswordField("abc", false)
	if string(f[:3]) != "abc" || f[3] != 0 || f[15] != 0 {
		t.Errorf("plain field = %v", f)
	}
}

// TestPasswordTooLong rejects passwords that do not fit.
func TestPasswordTooLong(t *testing.T) {
	if _, err := PasswordField(strings.Repeat("x", 16), false); !errors.Is(err, ErrPasswordTooLong) {
		t.Errorf("err = %v, want ErrPasswordTooLong", err)
	}
	if _, err := PasswordField(strings.Repeat("x", 15), true); err != nil {
		t.Errorf("15 bytes must be accepted: %v", err)
	}
}
