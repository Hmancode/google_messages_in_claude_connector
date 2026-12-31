//go:build !windows

package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// KeyEnv names the environment variable holding the key that encrypts the
// session file: 32 random bytes in base64 (`openssl rand -base64 32`).
const KeyEnv = "GM_READER_KEY"

// ErrNoKey means the file is encrypted but no key was given.
var ErrNoKey = errors.New("the session file is encrypted, but " + KeyEnv + " is not set")

// Encrypted reports whether the session file is encrypted. Without a key it
// relies on file permissions only.
func Encrypted() bool {
	k, err := key()
	return err == nil && k != nil
}

func key() ([]byte, error) {
	v := strings.TrimSpace(os.Getenv(KeyEnv))
	if v == "" {
		return nil, nil
	}
	k, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(k) != 32 {
		return nil, fmt.Errorf("%s must be 32 random bytes in base64 (make one with: openssl rand -base64 32)", KeyEnv)
	}
	return k, nil
}

func aead(k []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func protect(plain []byte) ([]byte, byte, error) {
	k, err := key()
	if err != nil {
		return nil, 0, err
	}
	if k == nil {
		return append([]byte(nil), plain...), modePlain, nil
	}
	g, err := aead(k)
	if err != nil {
		return nil, 0, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, 0, err
	}
	return g.Seal(nonce, nonce, plain, magic), modeKey, nil
}

func unprotect(body []byte, mode byte) ([]byte, error) {
	switch mode {
	case modePlain:
		return append([]byte(nil), body...), nil
	case modeKey:
		k, err := key()
		if err != nil {
			return nil, err
		}
		if k == nil {
			return nil, ErrNoKey
		}
		g, err := aead(k)
		if err != nil {
			return nil, err
		}
		if len(body) < g.NonceSize() {
			return nil, errors.New("session file is too short")
		}
		plain, err := g.Open(nil, body[:g.NonceSize()], body[g.NonceSize():], magic)
		if err != nil {
			return nil, fmt.Errorf("the session file could not be decrypted: wrong %s, or the file was changed", KeyEnv)
		}
		return plain, nil
	}
	return nil, ErrWrongMode
}

// Subkey derives a separate key for one purpose, or nil without a key.
func Subkey(purpose string) []byte {
	k, err := key()
	if err != nil || k == nil {
		return nil
	}
	m := hmac.New(sha256.New, k)
	m.Write([]byte(purpose))
	return m.Sum(nil)
}
