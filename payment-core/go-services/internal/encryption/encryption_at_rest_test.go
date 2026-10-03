package encryption

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestLocalEnvelopeRoundTrip(t *testing.T) {
	os.Setenv("PAYGATE_LOCAL_KEK", strings.Repeat("k", 40))
	defer os.Unsetenv("PAYGATE_LOCAL_KEK")
	v := NewVaultKeyManager("", "", "") // no vault → local fallback
	ctx := context.Background()

	dataKey := []byte("0123456789abcdef0123456789abcdef")
	enc, err := v.EncryptDataKey(ctx, "master-1", dataKey)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if string(enc) == string(dataKey) {
		t.Fatal("ciphertext equals plaintext")
	}
	dec, err := v.DecryptDataKey(ctx, "master-1", enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if string(dec) != string(dataKey) {
		t.Fatalf("round trip mismatch: %q", dec)
	}
}

func TestLocalEnvelopeRejectsMissingKEK(t *testing.T) {
	os.Unsetenv("PAYGATE_LOCAL_KEK")
	v := NewVaultKeyManager("", "", "")
	_, err := v.EncryptDataKey(context.Background(), "master-1", []byte("secret"))
	if err == nil || !strings.Contains(err.Error(), "PAYGATE_LOCAL_KEK") {
		t.Fatalf("expected KEK-required error, got %v", err)
	}
}

func TestLocalRotateExplicitError(t *testing.T) {
	os.Setenv("PAYGATE_LOCAL_KEK", strings.Repeat("k", 40))
	defer os.Unsetenv("PAYGATE_LOCAL_KEK")
	v := NewVaultKeyManager("", "", "")
	err := v.RotateKey(context.Background(), "master-1")
	if err == nil {
		t.Fatal("local rotate should be an explicit error, not a silent no-op")
	}
}

func TestTamperedCiphertextFails(t *testing.T) {
	os.Setenv("PAYGATE_LOCAL_KEK", strings.Repeat("k", 40))
	defer os.Unsetenv("PAYGATE_LOCAL_KEK")
	v := NewVaultKeyManager("", "", "")
	ctx := context.Background()
	enc, _ := v.EncryptDataKey(ctx, "m", []byte("0123456789abcdef0123456789abcdef"))
	enc[len(enc)-1] ^= 0xFF // flip a bit
	if _, err := v.DecryptDataKey(ctx, "m", enc); err == nil {
		t.Fatal("tampered ciphertext decrypted — GCM auth failed")
	}
}
