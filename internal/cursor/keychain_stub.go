//go:build !darwin

package cursor

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"time"
)

func init() {
	keychainPassword = keychainPasswordExec
}

// keychainPasswordExec uses the security CLI where the Security framework is
// unavailable (non-macOS builds still compile for CI).
func keychainPasswordExec() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keychainTimeout)
	defer cancel()
	out, err := exec.CommandContext(
		ctx, "security", "find-generic-password", "-w",
		"-s", keychainService, "-a", keychainAccount,
	).Output()
	if err != nil {
		return nil, fmt.Errorf("read %q from the keychain: %w", keychainService, err)
	}
	return bytes.TrimRight(out, "\n"), nil
}