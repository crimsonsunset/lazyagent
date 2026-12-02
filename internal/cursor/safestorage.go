package cursor

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Cursor 3.32+ stores cursorAuth/accessToken as "cursor-safe-storage:v1:" plus
// base64 of an Electron safeStorage.encryptString blob (fellowship#258). On
// macOS that blob is Chromium's "v10" format: AES-128-CBC with a 16-space IV
// and a key derived by PBKDF2-SHA1 from the "Cursor Safe Storage" keychain
// password, salt "saltysalt", 1003 iterations.
const (
	safeStoragePrefix  = "cursor-safe-storage:v1:"
	safeStorageVersion = "v10"
	keychainService    = "Cursor Safe Storage"
	keychainAccount    = "Cursor Key"
	keychainTimeout    = 10 * time.Second
	keychainRetryAfter = 5 * time.Minute
)

// errKeychainPromptPending is returned when the native keychain read is still
// blocked on a prompt after keychainTimeout. Do not cache it in safeStorageKey:
// the read may succeed moments later while keychainCall stays in flight.
var errKeychainPromptPending = errors.New(`timed out waiting for the "Cursor Safe Storage" keychain prompt; click Always Allow for lazyagent`)

// keychainPassword reads the safe-storage password; set per-build in init (darwin+cgo:
// Security.framework). Tests stub this var directly.
var keychainPassword func() ([]byte, error)

// ponytail: the derived key and the last keychain failure are package state;
// one process reads one keychain item. A failure is retried after
// keychainRetryAfter so a pending or denied prompt doesn't block every poll.
var (
	safeKeyMu     sync.Mutex
	safeKey       []byte
	safeKeyErr    error
	safeKeyFailed time.Time
)

// safeStorageKey returns the AES key derived from the keychain password,
// asking the keychain once per process (or once per keychainRetryAfter after a
// failure).
func safeStorageKey() ([]byte, error) {
	safeKeyMu.Lock()
	defer safeKeyMu.Unlock()
	if safeKey != nil {
		return safeKey, nil
	}
	if safeKeyErr != nil && time.Since(safeKeyFailed) < keychainRetryAfter {
		return nil, safeKeyErr
	}
	password, err := keychainPassword()
	if err != nil {
		if !errors.Is(err, errKeychainPromptPending) {
			safeKeyErr, safeKeyFailed = err, time.Now()
		}
		return nil, err
	}
	key, err := pbkdf2.Key(sha1.New, string(password), []byte("saltysalt"), 1003, 16)
	if err != nil {
		return nil, err
	}
	safeKey, safeKeyErr = key, nil
	return key, nil
}

// decodeAccessToken returns the plaintext token for a cursorAuth/accessToken
// value: plaintext values pass through, safe-storage values are decrypted.
func decodeAccessToken(value string) (string, error) {
	encoded, isWrapped := strings.CutPrefix(value, safeStoragePrefix)
	if !isWrapped {
		return value, nil
	}
	blob, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("decode safe-storage token: %w", err)
	}
	ciphertext, hasVersion := bytes.CutPrefix(blob, []byte(safeStorageVersion))
	if !hasVersion {
		return "", errors.New("safe-storage token: unsupported format (want v10, macOS only)")
	}
	key, err := safeStorageKey()
	if err != nil {
		return "", err
	}
	plaintext, err := decryptCBC(key, ciphertext)
	if err != nil {
		return "", fmt.Errorf("decrypt safe-storage token: %w", err)
	}
	return string(plaintext), nil
}

// decryptCBC decrypts Chromium's AES-128-CBC (16-space IV, PKCS#7 padding).
func decryptCBC(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("ciphertext is not a whole number of blocks")
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, bytes.Repeat([]byte(" "), aes.BlockSize)).CryptBlocks(plaintext, ciphertext)
	pad := int(plaintext[len(plaintext)-1])
	if pad == 0 || pad > aes.BlockSize || !bytes.Equal(plaintext[len(plaintext)-pad:], bytes.Repeat([]byte{byte(pad)}, pad)) {
		return nil, errors.New("bad padding (wrong keychain key?)")
	}
	return plaintext[:len(plaintext)-pad], nil
}
