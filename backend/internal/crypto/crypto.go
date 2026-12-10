// Package crypto provides the AES-GCM encryption used for credentials at
// rest (dev-plan §0.5 protocol B). Every encryption uses a fresh random
// nonce; authentication failures are explicit errors — never silent.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// SecretPrefix marks a versioned encrypted string value stored in a text
// column that may also contain legacy plaintext (e.g. webhook/heartbeat URLs).
const SecretPrefix = "enc:v1:"

// ErrAuthFailed means the ciphertext failed authentication: the master key
// is wrong or the data was corrupted. Callers must surface this explicitly
// (protocol B), e.g. "recorded credentials must be re-entered".
var ErrAuthFailed = errors.New("credential decryption failed: wrong master key or corrupted data")

// Encrypt seals plaintext with AES-256-GCM under key (32 bytes) and returns
// base64(nonce || ciphertext). Each call draws a unique random nonce.
func Encrypt(key, plaintext []byte) (string, error) {
	gcm, err := cipherFor(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt opens a value produced by Encrypt. It returns ErrAuthFailed
// (wrapped) when authentication fails.
func Decrypt(key []byte, encoded string) ([]byte, error) {
	gcm, err := cipherFor(key)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: not base64", ErrAuthFailed)
	}
	if len(raw) < gcm.NonceSize() {
		return nil, fmt.Errorf("%w: truncated", ErrAuthFailed)
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, ErrAuthFailed
	}
	return plain, nil
}

// EncryptSecretString encrypts a non-empty secret string (skipping sentinel
// values "" and "-" and already-encrypted values) with SecretPrefix.
func EncryptSecretString(key []byte, plain string) (string, error) {
	if plain == "" || plain == "-" || strings.HasPrefix(plain, SecretPrefix) {
		return plain, nil
	}
	enc, err := Encrypt(key, []byte(plain))
	if err != nil {
		return "", err
	}
	return SecretPrefix + enc, nil
}

// DecryptSecretString decrypts a SecretPrefix-tagged string, passing through
// "", "-", and legacy unencrypted plaintext unchanged.
func DecryptSecretString(key []byte, stored string) (string, error) {
	if stored == "" || stored == "-" {
		return stored, nil
	}
	if !strings.HasPrefix(stored, SecretPrefix) {
		return stored, nil
	}
	if len(key) == 0 {
		return "", ErrAuthFailed
	}
	b, err := Decrypt(key, strings.TrimPrefix(stored, SecretPrefix))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// IsEncryptedSecret reports whether stored carries the encrypted prefix.
func IsEncryptedSecret(stored string) bool {
	return strings.HasPrefix(stored, SecretPrefix)
}

// MaskURL returns a redacted display representation of a webhook or heartbeat
// URL that preserves scheme and host while hiding userinfo, path, query, and
// fragment (which commonly carry bearer tokens). Empty and "-" sentinels pass
// through unchanged.
func MaskURL(raw string) string {
	if raw == "" || raw == "-" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "***"
	}
	hasSecretPart := u.User != nil ||
		(u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" ||
		u.Fragment != ""
	if hasSecretPart {
		return u.Scheme + "://" + u.Host + "/***"
	}
	return u.Scheme + "://" + u.Host
}

// DeriveSubkey derives a domain-separated 32-byte key from the master key
// using HKDF-SHA256.
func DeriveSubkey(masterKey []byte, info string) ([]byte, error) {
	if len(masterKey) != 32 {
		return nil, errors.New("master key must be 32 bytes")
	}
	return hkdf.Key(sha256.New, masterKey, nil, info, 32)
}

func cipherFor(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("master key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
