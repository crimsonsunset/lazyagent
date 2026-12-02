//go:build !darwin || !cgo

package cursor

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
)

func init() {
	keychainPassword = keychainPasswordExec
}

// keychainPasswordExec uses the security CLI where the Security framework call
// is not compiled in (non-macOS, or the CGO_ENABLED=0 darwin-cli build). On
// macOS the keychain then trusts /usr/bin/security, not lazyagent.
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
