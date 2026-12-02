package cursor

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/base64"
	"testing"
)

// TestDecodeAccessToken checks a token wrapped the way Electron safeStorage
// does on macOS decrypts, and a plaintext token passes through untouched.
func TestDecodeAccessToken(t *testing.T) {
	keychainPassword = func() ([]byte, error) { return []byte("secret"), nil }
	safeKey, safeKeyErr = nil, nil
	t.Cleanup(func() { safeKey = nil })

	const jwt = "aaa.bbb.ccc"
	key, err := pbkdf2.Key(sha1.New, "secret", []byte("saltysalt"), 1003, 16)
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(jwt)%aes.BlockSize
	plaintext := append([]byte(jwt), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(key)
	ciphertext := make([]byte, len(plaintext))
	cipher.NewCBCEncrypter(block, bytes.Repeat([]byte(" "), aes.BlockSize)).CryptBlocks(ciphertext, plaintext)
	wrapped := safeStoragePrefix + base64.StdEncoding.EncodeToString(append([]byte("v10"), ciphertext...))

	if got, err := decodeAccessToken(wrapped); err != nil || got != jwt {
		t.Errorf("decodeAccessToken(wrapped) = %q, %v; want %q", got, err, jwt)
	}
	if got, err := decodeAccessToken(jwt); err != nil || got != jwt {
		t.Errorf("decodeAccessToken(plain) = %q, %v; want passthrough", got, err)
	}
	notV10 := safeStoragePrefix + base64.StdEncoding.EncodeToString(append([]byte("v11"), ciphertext...))
	if _, err := decodeAccessToken(notV10); err == nil {
		t.Error("decodeAccessToken(v11) succeeded, want an unsupported-format error")
	}
}
