//go:build !windows

package secure

import (
	"bytes"
	"encoding/base64"
	"errors"
	"testing"
)

func TestKeyEncryption(t *testing.T) {
	secret := []byte("canary-secret-value")
	k1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	k2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	t.Setenv(KeyEnv, k1)
	if !Encrypted() {
		t.Fatal("a valid key must turn encryption on")
	}
	sealed, err := Seal(secret)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, secret) {
		t.Fatal("the secret is readable in the sealed file")
	}
	if got, err := Open(sealed); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("round trip: %v", err)
	}
	bad := bytes.Clone(sealed)
	bad[len(bad)-1] ^= 1
	if _, err := Open(bad); err == nil {
		t.Fatal("a changed file must not open")
	}
	t.Setenv(KeyEnv, k2)
	if _, err := Open(sealed); err == nil {
		t.Fatal("the wrong key must not open the file")
	}
	t.Setenv(KeyEnv, "")
	if _, err := Open(sealed); !errors.Is(err, ErrNoKey) {
		t.Fatalf("want ErrNoKey, got %v", err)
	}
	t.Setenv(KeyEnv, "too-short")
	if _, err := Seal(secret); err == nil || Encrypted() {
		t.Fatal("a bad key must be an error, never silent plain text")
	}
}
