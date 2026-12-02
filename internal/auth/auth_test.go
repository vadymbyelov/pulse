// These auth tests need neither PostgreSQL nor listening sockets.
// Go discovers functions named TestXxx in *_test.go files automatically; no JUnit
// annotation is necessary. Fatal stops a test immediately, while Error records a
// failure and allows the remaining assertions to run.
package auth

import "testing"

// TestPasswordsAndTokens exercises hashing, salt uniqueness, malformed inputs,
// password-length validation, and random-token formatting.
//
// Parameters:
//   - t: Go’s test controller, used for assertions, failure reports, and skipping.
//
// Returns: nothing; assertion failures are recorded through t.
//
// These assertions cover externally meaningful contracts rather than a specific
// password hash value, because a fresh salt must change that value each time.
func TestPasswordsAndTokens(t *testing.T) {
	hash, err := Password("a-long-test-password")
	if err != nil {
		t.Fatal(err)
	}
	if !Verify(hash, "a-long-test-password") || Verify(hash, "wrong-password") {
		t.Fatal("password verification failed")
	}
	other, _ := Password("a-long-test-password")
	if hash == other {
		t.Fatal("password salts reused")
	}
	for _, bad := range []string{"", "pbkdf2-sha256$600000$bad$bad", "pbkdf2-sha256$999999999$salt$00"} {
		if Verify(bad, "a-long-test-password") {
			t.Fatal("accepted malformed hash")
		}
	}
	if _, err = Password("short"); err == nil {
		t.Fatal("accepted short password")
	}
	a, b := Token(), Token()
	if a == b || len(a) != 64 || Digest(a) == a {
		t.Fatal("invalid tokens")
	}
}
