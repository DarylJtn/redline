package dashboardpassword

import (
	"strings"
	"testing"
)

func TestHashMatchesOnlyItsPassword(t *testing.T) {
	const password = "correct horse battery"
	first, err := Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || strings.Contains(first, password) {
		t.Fatal("hashes must be salted and must not contain the password")
	}
	for candidate, want := range map[string]bool{
		password: true, password + " ": false, "Correct horse battery": false, "": false,
		strings.Repeat("x", MaxBytes+1): false,
	} {
		if got, err := Matches(first, candidate); err != nil || got != want {
			t.Fatalf("Matches(%d characters)=%t %v, want %t", len(candidate), got, err, want)
		}
	}
}

func TestMatchesRejectsDamagedHash(t *testing.T) {
	good, err := Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"", "plain", prefix, prefix + "$", good[:len(good)-4], strings.Replace(good, "t=2", "t=1", 1)} {
		if ok, err := Matches(hash, ""); ok || err == nil {
			t.Fatalf("damaged hash %q: ok=%t err=%v", hash, ok, err)
		}
	}
}

func TestValidate(t *testing.T) {
	for password, valid := range map[string]bool{
		"123456789": false, "1234567890": true, "ééééééééé": false, "éééééééééé": true,
		"line one\nline two": false, "bad\xffutf8 bytes": false,
		strings.Repeat("x", MaxBytes): true, strings.Repeat("x", MaxBytes+1): false,
	} {
		if err := Validate(password); (err == nil) != valid {
			t.Errorf("Validate(%q)=%v, want valid=%t", password, err, valid)
		}
	}
}
