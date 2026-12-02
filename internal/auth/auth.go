// Package auth supplies password hashing and random session-token helpers.
// Think of this package as a small collection of static Java utility methods:
// there is no mutable service instance and nothing here talks to the database.
//
// A Go name starting with an uppercase letter is exported (roughly public).
// Lowercase names, such as iterations, are visible only inside this package.
// Errors are ordinary return values; callers check them instead of catching an
// exception. Passwords and bearer tokens must never be written to logs.
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"
)

// iterations is the PBKDF2 work factor, deliberately expensive per password
// guess. It is persisted in the hash format so verification knows the recipe.
const iterations = 600000

// Token creates an unpredictable, 256-bit token using the operating system’s
// cryptographic random source.
//
// Returns: a 64-character hexadecimal string suitable for a session token or salt.
//
// The byte slice is like a Java byte[]; hexadecimal encoding makes it safe
// to store in a cookie. A random-source failure panics rather than issuing a
// predictable token. Callers must treat the result as a credential.
func Token() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Digest hashes an already-random token for storage and lookup.
//
// Parameters:
//   - token: the raw cookie token received from the browser.
//
// Returns: the SHA-256 digest encoded as hexadecimal.
//
// This fast hash is appropriate for high-entropy random tokens. It is not
// the password-hashing function: human passwords need Password’s slow KDF.
func Digest(token string) string {
	// Sum256 returns a fixed-size [32]byte array. sum[:] creates a slice view
	// over the whole array, which is the type hex.EncodeToString accepts.
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Password derives a salted password hash for a newly registered account.
//
// Parameters:
//   - password: the plaintext password, between 12 and 128 UTF-8 bytes.
//
// Returns: the algorithm, work factor, salt, and derived key in one string, plus an error; a nil error means success.
//
// Java comparison: this is similar to using SecretKeyFactory with PBKDF2.
// A new random salt means identical passwords produce different stored hashes.
// The plaintext is used only for derivation and is not included in the result.
func Password(password string) (string, error) {
	// Unlike Java String.length(), len(string) counts UTF-8 bytes, not UTF-16
	// code units or user-perceived characters.
	if len(password) < 12 || len(password) > 128 {
		return "", errors.New("use a password between 12 and 128 bytes")
	}
	salt := Token()
	key, err := pbkdf2.Key(sha256.New, password, []byte(salt), iterations, 32)
	return "pbkdf2-sha256$600000$" + salt + "$" + hex.EncodeToString(key), err
}

// Verify checks a supplied password against a previously stored hash.
//
// Parameters:
//   - hash: the complete encoded value returned by Password.
//   - password: the candidate plaintext supplied during login.
//
// Returns: true only when the format is supported and the derived key matches.
//
// Malformed values return false, so callers can present one ordinary login
// failure. The final byte comparison is constant-time for equal-length inputs;
// a normal string comparison can reveal where the first difference occurs.
func Verify(hash, password string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" || parts[1] != "600000" || len(password) > 128 {
		return false
	}
	expected, err := hex.DecodeString(parts[3])
	if err != nil {
		return false
	}
	key, err := pbkdf2.Key(sha256.New, password, []byte(parts[2]), iterations, 32)
	return err == nil && subtle.ConstantTimeCompare(key, expected) == 1
}
