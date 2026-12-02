package cursor

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// stubKeychain makes the keychain return password and clears the cached key.
func stubKeychain(t *testing.T, password string) {
	t.Helper()
	prev := keychainPassword
	keychainPassword = func() ([]byte, error) { return []byte(password), nil }
	safeKey, safeKeyErr = nil, nil
	t.Cleanup(func() { keychainPassword, safeKey, safeKeyErr = prev, nil, nil })
}

// wrapSafeStorage encrypts token the way Electron safeStorage does on macOS
// and adds Cursor's "cursor-safe-storage:v1:" prefix.
func wrapSafeStorage(t *testing.T, password, token, version string) string {
	t.Helper()
	key, err := pbkdf2.Key(sha1.New, password, []byte("saltysalt"), 1003, 16)
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(token)%aes.BlockSize
	plaintext := append([]byte(token), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(key)
	ciphertext := make([]byte, len(plaintext))
	cipher.NewCBCEncrypter(block, bytes.Repeat([]byte(" "), aes.BlockSize)).CryptBlocks(ciphertext, plaintext)
	return safeStoragePrefix + base64.StdEncoding.EncodeToString(append([]byte(version), ciphertext...))
}

// TestSafeStorageKeyDoesNotCacheKeychainPromptPending retries immediately after
// a prompt wait timeout instead of honoring keychainRetryAfter.
func TestSafeStorageKeyDoesNotCacheKeychainPromptPending(t *testing.T) {
	prev := keychainPassword
	safeKey, safeKeyErr, safeKeyFailed = nil, nil, time.Time{}
	t.Cleanup(func() {
		keychainPassword = prev
		safeKey, safeKeyErr = nil, nil
	})

	var calls int
	keychainPassword = func() ([]byte, error) {
		calls++
		if calls == 1 {
			return nil, errKeychainPromptPending
		}
		return []byte("secret"), nil
	}
	if _, err := safeStorageKey(); !errors.Is(err, errKeychainPromptPending) {
		t.Fatalf("first safeStorageKey: %v", err)
	}
	if _, err := safeStorageKey(); err != nil {
		t.Fatalf("second safeStorageKey: %v", err)
	}
	if calls != 2 {
		t.Fatalf("keychainPassword calls = %d, want 2", calls)
	}
}

// TestDecodeAccessToken checks a token wrapped the way Electron safeStorage
// does on macOS decrypts, and a plaintext token passes through untouched.
func TestDecodeAccessToken(t *testing.T) {
	stubKeychain(t, "secret")
	const jwt = "aaa.bbb.ccc"

	if got, err := decodeAccessToken(wrapSafeStorage(t, "secret", jwt, "v10")); err != nil || got != jwt {
		t.Errorf("decodeAccessToken(wrapped) = %q, %v; want %q", got, err, jwt)
	}
	if got, err := decodeAccessToken(jwt); err != nil || got != jwt {
		t.Errorf("decodeAccessToken(plain) = %q, %v; want passthrough", got, err)
	}
	if _, err := decodeAccessToken(wrapSafeStorage(t, "secret", jwt, "v11")); err == nil {
		t.Error("decodeAccessToken(v11) succeeded, want an unsupported-format error")
	}
}

// TestReadAuthFollowsRefresh rewrites cursorAuth/accessToken the way Molten's
// cursorSession.save does on a renewal or sign-in, and checks the next read
// returns the new token in the same process (fellowship#258 AC 2).
func TestReadAuthFollowsRefresh(t *testing.T) {
	stubKeychain(t, "secret")
	path := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)"); err != nil {
		t.Fatal(err)
	}

	if _, ok, err := readAuthAt(path); ok || err != nil {
		t.Fatalf("signed out: ok=%v err=%v, want ok=false err=nil", ok, err)
	}
	for _, token := range []string{"old.token.jwt", "renewed.token.jwt"} {
		if _, err := db.Exec("INSERT INTO ItemTable (key, value) VALUES ('cursorAuth/accessToken', ?)", wrapSafeStorage(t, "secret", token, "v10")); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := readAuthAt(path); err != nil || !ok || got != token {
			t.Errorf("readAuthAt = %q, %v, %v; want %q", got, ok, err, token)
		}
	}
}
