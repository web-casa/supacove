package crypto

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func testKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	return key
}

func TestRoundtripAndUniqueNonce(t *testing.T) {
	key := testKey()
	plain := []byte("postgres://app:CANARY-pw@db:5432/appdb")
	e1, err := Encrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := Encrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	if e1 == e2 {
		t.Fatal("unique nonce required: two encryptions of the same plaintext differ")
	}
	got, err := Decrypt(key, e1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("roundtrip mismatch: %q", got)
	}
}

func TestDecryptWrongKeyFailsExplicitly(t *testing.T) {
	e, _ := Encrypt(testKey(), []byte("secret"))
	other := testKey()
	other[0] ^= 0xFF
	_, err := Decrypt(other, e)
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("want ErrAuthFailed, got %v", err)
	}
}

func TestDecryptCorruptionFailsExplicitly(t *testing.T) {
	key := testKey()
	e, _ := Encrypt(key, []byte("secret"))
	corrupted := e[:len(e)-2] + "xx"
	_, err := Decrypt(key, corrupted)
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("corrupted ciphertext must be ErrAuthFailed, got %v", err)
	}
	if !strings.Contains(ErrAuthFailed.Error(), "credential decryption failed") {
		t.Fatal("auth failure message must be explicit about what happened")
	}
}

func TestRejectsBadKeySize(t *testing.T) {
	if _, err := Encrypt([]byte("short"), []byte("x")); err == nil {
		t.Fatal("non-32-byte key must be rejected")
	}
}

func TestSecretStringRoundtripAndSentinels(t *testing.T) {
	key := testKey()
	for _, sentinel := range []string{"", "-"} {
		enc, err := EncryptSecretString(key, sentinel)
		if err != nil || enc != sentinel {
			t.Fatalf("sentinel %q must stay unchanged, got %q err=%v", sentinel, enc, err)
		}
		dec, err := DecryptSecretString(key, sentinel)
		if err != nil || dec != sentinel {
			t.Fatalf("decrypt sentinel %q got %q err=%v", sentinel, dec, err)
		}
	}

	raw := "https://hooks.slack.com/services/T00/B00/SECRET"
	enc, err := EncryptSecretString(key, raw)
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncryptedSecret(enc) || strings.Contains(enc, "SECRET") {
		t.Fatalf("expected encrypted secret, got %q", enc)
	}
	// Idempotent if already encrypted.
	enc2, err := EncryptSecretString(key, enc)
	if err != nil || enc2 != enc {
		t.Fatalf("already-encrypted value should pass through unchanged")
	}
	dec, err := DecryptSecretString(key, enc)
	if err != nil || dec != raw {
		t.Fatalf("decrypt mismatch: got %q err=%v", dec, err)
	}
	// Legacy plaintext passes through DecryptSecretString.
	legacy, err := DecryptSecretString(key, raw)
	if err != nil || legacy != raw {
		t.Fatalf("legacy plaintext mismatch: got %q err=%v", legacy, err)
	}
}

func TestMaskURL(t *testing.T) {
	cases := map[string]string{ //nolint:gosec // G101: synthetic test fixture URLs
		"":  "",
		"-": "-",
		"https://hooks.slack.com/services/T0/B0/XXXX": "https://hooks.slack.com/***",
		"https://hc-ping.com/abc-123?token=example":   "https://hc-ping.com/***",
		"https://user:pass@example.com":               "https://example.com/***",
		"https://example.com":                         "https://example.com",
		"https://example.com/":                        "https://example.com",
		"://bad-url":                                  "***",
	}
	for in, want := range cases {
		if got := MaskURL(in); got != want {
			t.Errorf("MaskURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeriveSubkey(t *testing.T) {
	key := testKey()
	k1, err := DeriveSubkey(key, "supacove-csrf-v2")
	if err != nil || len(k1) != 32 {
		t.Fatalf("DeriveSubkey failed: len=%d err=%v", len(k1), err)
	}
	if bytes.Equal(k1, key) {
		t.Fatal("derived subkey must differ from master key")
	}
	k2, _ := DeriveSubkey(key, "supacove-other")
	if bytes.Equal(k1, k2) {
		t.Fatal("distinct info labels must yield distinct subkeys")
	}
}
