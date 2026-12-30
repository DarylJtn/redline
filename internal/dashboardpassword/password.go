// Package dashboardpassword hashes and checks the password that signs a
// browser in to the dashboard. Only the hash is ever stored.
package dashboardpassword

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	// MinLength is counted in characters, MaxBytes in bytes.
	MinLength = 10
	MaxBytes  = 256

	// OWASP's Argon2id baseline: 19 MiB, two passes, one lane.
	memoryKiB  = 19 * 1024
	iterations = 2
	lanes      = 1
	saltBytes  = 16
	keyBytes   = 32
)

var prefix = fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$", argon2.Version, memoryKiB, iterations, lanes)

// Validate reports why a new password cannot be used.
func Validate(password string) error {
	if !utf8.ValidString(password) || strings.ContainsAny(password, "\r\n\x00") {
		return errors.New("password contains characters that cannot be typed into the sign-in page")
	}
	if utf8.RuneCountInString(password) < MinLength {
		return fmt.Errorf("password must be at least %d characters", MinLength)
	}
	if len(password) > MaxBytes {
		return fmt.Errorf("password must be at most %d bytes", MaxBytes)
	}
	return nil
}

// Hash returns a salted Argon2id hash in the standard encoded form.
func Hash(password string) (string, error) {
	if err := Validate(password); err != nil {
		return "", err
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	return prefix + encode(salt) + "$" + encode(derive(password, salt)), nil
}

// Matches reports whether password produced hash. A hash this build does not
// understand is an error, so it is never mistaken for a wrong password.
func Matches(hash, password string) (bool, error) {
	rest, ok := strings.CutPrefix(hash, prefix)
	if !ok {
		return false, errors.New("stored dashboard password has an unknown format")
	}
	encodedSalt, encodedKey, _ := strings.Cut(rest, "$")
	salt, saltErr := base64.RawStdEncoding.DecodeString(encodedSalt)
	key, keyErr := base64.RawStdEncoding.DecodeString(encodedKey)
	if saltErr != nil || keyErr != nil || len(salt) != saltBytes || len(key) != keyBytes {
		return false, errors.New("stored dashboard password is damaged")
	}
	if len(password) > MaxBytes {
		return false, nil
	}
	return subtle.ConstantTimeCompare(derive(password, salt), key) == 1, nil
}

func derive(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, iterations, memoryKiB, lanes, keyBytes)
}

func encode(value []byte) string { return base64.RawStdEncoding.EncodeToString(value) }
