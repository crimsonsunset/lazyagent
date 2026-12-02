//go:build darwin && cgo

package cursor

/*
#cgo LDFLAGS: -framework Security
#include <Security/Security.h>
#include <stdlib.h>

// readGenericPassword loads one generic keychain item into *out (caller frees with free).
static OSStatus readGenericPassword(const char *service, const char *account, char **out, int *outLen) {
	if (out == NULL || outLen == NULL) {
		return errSecParam;
	}
	*out = NULL;
	*outLen = 0;

	CFStringRef serviceStr = CFStringCreateWithCString(NULL, service, kCFStringEncodingUTF8);
	CFStringRef accountStr = CFStringCreateWithCString(NULL, account, kCFStringEncodingUTF8);
	if (serviceStr == NULL || accountStr == NULL) {
		if (serviceStr != NULL) CFRelease(serviceStr);
		if (accountStr != NULL) CFRelease(accountStr);
		return errSecAllocate;
	}

	const void *keys[] = {kSecClass, kSecAttrService, kSecAttrAccount, kSecReturnData, kSecMatchLimit};
	const void *vals[] = {kSecClassGenericPassword, serviceStr, accountStr, kCFBooleanTrue, kSecMatchLimitOne};
	CFDictionaryRef query = CFDictionaryCreate(
		NULL, keys, vals, 5,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFRelease(serviceStr);
	CFRelease(accountStr);
	if (query == NULL) {
		return errSecAllocate;
	}

	CFTypeRef item = NULL;
	OSStatus status = SecItemCopyMatching(query, &item);
	CFRelease(query);
	if (status != errSecSuccess) {
		return status;
	}

	CFDataRef data = (CFDataRef)item;
	CFIndex len = CFDataGetLength(data);
	if (len < 0 || len > 1<<20) {
		CFRelease(item);
		return errSecDecode;
	}
	*outLen = (int)len;
	*out = (char *)malloc((size_t)len);
	if (*out == NULL) {
		CFRelease(item);
		return errSecAllocate;
	}
	CFDataGetBytes(data, CFRangeMake(0, len), (UInt8 *)*out);
	CFRelease(item);
	return errSecSuccess;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

func init() {
	keychainPassword = keychainPasswordDarwin
}

type keychainResult struct {
	password []byte
	err      error
}

// keychainCall is the one SecItemCopyMatching in flight. It outlives a timed-out
// wait so a pending "Always Allow" prompt is answered once, not stacked per poll.
var (
	keychainMu   sync.Mutex
	keychainCall chan keychainResult
)

// keychainPasswordDarwin reads the safe-storage password, waiting at most
// keychainTimeout. SecItemCopyMatching blocks until the user answers the
// keychain prompt, which would otherwise hang every limits poll.
func keychainPasswordDarwin() ([]byte, error) {
	keychainMu.Lock()
	if keychainCall == nil {
		call := make(chan keychainResult, 1)
		keychainCall = call
		go func() {
			password, err := readKeychainPassword()
			call <- keychainResult{password, err}
		}()
	}
	call := keychainCall
	keychainMu.Unlock()

	select {
	case res := <-call:
		keychainMu.Lock()
		keychainCall = nil
		keychainMu.Unlock()
		return res.password, res.err
	case <-time.After(keychainTimeout):
		return nil, errors.New(`timed out waiting for the "Cursor Safe Storage" keychain prompt; click Always Allow for lazyagent`)
	}
}

// readKeychainPassword reads the safe-storage password with SecItemCopyMatching
// so macOS ties keychain access to lazyagent, not /usr/bin/security.
func readKeychainPassword() ([]byte, error) {
	service := C.CString(keychainService)
	account := C.CString(keychainAccount)
	defer C.free(unsafe.Pointer(service))
	defer C.free(unsafe.Pointer(account))
	var out *C.char
	var outLen C.int
	st := C.readGenericPassword(service, account, &out, &outLen)
	if st != C.errSecSuccess {
		return nil, fmt.Errorf("read %q from the keychain (allow lazyagent in the prompt): %w", keychainService, secError(st))
	}
	defer C.free(unsafe.Pointer(out))
	return C.GoBytes(unsafe.Pointer(out), outLen), nil
}

// secError maps common Security framework status codes for error wrapping.
func secError(st C.OSStatus) error {
	switch st {
	case C.errSecItemNotFound:
		return fmt.Errorf("item not found")
	case C.errSecUserCanceled, C.errSecAuthFailed:
		return fmt.Errorf("user denied or auth failed")
	default:
		return fmt.Errorf("status %d", int(st))
	}
}
