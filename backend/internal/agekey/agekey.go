// Package agekey manages the age key lifecycle per protocol B (dev-plan
// §0.5): the instance holds ONLY the recipient (public key) used to encrypt
// backups; the identity (private key) is displayed once at generation for
// offline storage and never persisted by this application. Losing the
// identity makes historical ciphertext permanently unreadable — that is by
// design and is communicated at generation time.
//
// Supported key formats:
//   - Post-quantum hybrid ML-KEM-768 + X25519 (default for new keys:
//     age1pq1… / AGE-SECRET-KEY-PQ-1…, FIPS 203; requires age CLI >= 1.3.0
//     for offline decryption).
//   - Classic X25519 (fully supported for existing instances and --classic:
//     age1… / AGE-SECRET-KEY-1…; works with age CLI >= 1.0).
package agekey

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"filippo.io/age"
)

const (
	// MaxRecipientLen caps accepted age recipient strings. Standard Bech32
	// ML-KEM-768 + X25519 recipients are 1,959 ASCII characters; 4,096 provides
	// generous headroom while keeping API inputs strictly bounded.
	MaxRecipientLen = 4096

	// AlgorithmHybrid identifies ML-KEM-768 + X25519 post-quantum hybrid keys.
	AlgorithmHybrid = "mlkem768x25519"
	// AlgorithmClassic identifies classic X25519 keys.
	AlgorithmClassic = "x25519"
	// AlgorithmUnknown indicates an empty or unrecognized recipient string.
	AlgorithmUnknown = "unknown"

	hybridRecipientPrefix  = "age1pq1"
	classicRecipientPrefix = "age1"
	hybridIdentityPrefix   = "AGE-SECRET-KEY-PQ-1"
)

// Generate creates a fresh post-quantum hybrid identity (ML-KEM-768 + X25519).
// The returned identity string (AGE-SECRET-KEY-PQ-1…) must be shown exactly
// once; only the recipient (age1pq1…) is stored by the application.
func Generate() (identity, recipient string, err error) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		return "", "", fmt.Errorf("generate hybrid age identity: %w", err)
	}
	return id.String(), id.Recipient().String(), nil
}

// GenerateClassic creates a classic X25519 identity (AGE-SECRET-KEY-1… /
// age1…) for environments whose offline recovery hosts only ship age < 1.3.0.
func GenerateClassic() (identity, recipient string, err error) {
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // SA1019: retained explicitly for --classic fallback when restore hosts ship age < 1.3.0
	if err != nil {
		return "", "", fmt.Errorf("generate classic age identity: %w", err)
	}
	return id.String(), id.Recipient().String(), nil
}

// IsPostQuantumRecipient reports whether recipient is a post-quantum hybrid
// recipient (age1pq1…).
func IsPostQuantumRecipient(recipient string) bool {
	return strings.HasPrefix(strings.TrimSpace(recipient), hybridRecipientPrefix)
}

// Algorithm classifies a recipient string into AlgorithmHybrid,
// AlgorithmClassic, or AlgorithmUnknown. It checks the canonical prefix only
// and does not replace full validation via ParseRecipient.
func Algorithm(recipient string) string {
	r := strings.TrimSpace(recipient)
	switch {
	case strings.HasPrefix(r, hybridRecipientPrefix):
		return AlgorithmHybrid
	case strings.HasPrefix(r, classicRecipientPrefix):
		return AlgorithmClassic
	default:
		return AlgorithmUnknown
	}
}

// Fingerprint is the stable key ID recorded in the instance and in every
// manifest: the first 16 bytes (32 hex chars) of SHA-256 over the trimmed
// recipient string.
func Fingerprint(recipient string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(recipient)))
	return hex.EncodeToString(sum[:16])
}

// ParseRecipient validates and parses a single age recipient string, accepting
// ONLY post-quantum hybrid (age1pq1…) and classic X25519 (age1…) recipients.
// Leading/trailing whitespace is trimmed for backwards compatibility; embedded
// whitespace, newlines, control characters, and overlong inputs are rejected.
func ParseRecipient(recipient string) (age.Recipient, error) {
	rcp := strings.TrimSpace(recipient)
	if rcp == "" {
		return nil, errors.New("parse age recipient: empty recipient")
	}
	if len(rcp) > MaxRecipientLen {
		return nil, fmt.Errorf("parse age recipient: exceeds maximum length (%d bytes)", MaxRecipientLen)
	}
	for _, r := range rcp {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return nil, errors.New("parse age recipient: contains unexpected whitespace or control character")
		}
	}
	if strings.HasPrefix(rcp, hybridRecipientPrefix) {
		parsed, err := age.ParseHybridRecipient(rcp)
		if err != nil {
			return nil, errors.New("parse age recipient: invalid hybrid ML-KEM-768+X25519 recipient")
		}
		return parsed, nil
	}
	parsed, err := age.ParseX25519Recipient(rcp) //nolint:staticcheck // SA1019: retained for backwards compatibility with existing X25519 recipients
	if err != nil {
		return nil, errors.New("parse age recipient: invalid X25519 recipient")
	}
	return parsed, nil
}

// IdentityKeyLine extracts the last non-empty, non-comment line from an
// identity payload (or "" if none exists). Callers such as secret redactors
// use this to scrub the raw private key even when comment headers are present.
func IdentityKeyLine(identity string) string {
	var line string
	for l := range strings.SplitSeq(strings.TrimSpace(identity), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		line = l
	}
	return line
}

// ParseIdentity parses an identity string (with optional comment lines, as
// produced by age-keygen and by our CLI output): the LAST non-empty,
// non-comment line MUST be a valid post-quantum hybrid (AGE-SECRET-KEY-PQ-1…)
// or classic X25519 (AGE-SECRET-KEY-1…) identity. Trailing garbage is rejected.
func ParseIdentity(identity string) (age.Identity, error) {
	line := IdentityKeyLine(identity)
	if line == "" {
		return nil, errors.New("parse age identity: no key line found")
	}
	if strings.HasPrefix(line, hybridIdentityPrefix) {
		id, err := age.ParseHybridIdentity(line)
		if err != nil {
			return nil, errors.New("parse age identity: invalid hybrid ML-KEM-768+X25519 identity")
		}
		return id, nil
	}
	id, err := age.ParseX25519Identity(line)
	if err != nil {
		return nil, errors.New("parse age identity: invalid X25519 identity")
	}
	return id, nil
}

// EncryptStream encrypts everything read from r to w for the recipient.
// The caller MUST fully consume w's side effect: the age writer only emits
// its final chunk on Close, which this function performs — callers treat a
// returned error as a failed artifact (protocol A commit chain).
func EncryptStream(recipient string, r io.Reader, w io.Writer) error {
	rcp, err := ParseRecipient(recipient)
	if err != nil {
		return err
	}
	aw, err := age.Encrypt(w, rcp)
	if err != nil {
		return fmt.Errorf("start age encryption: %w", err)
	}
	if _, err := io.Copy(aw, r); err != nil {
		_ = aw.Close() // cleanup on the failure path; the copy error wins
		return fmt.Errorf("copy into age writer: %w", err)
	}
	if err := aw.Close(); err != nil {
		return fmt.Errorf("close age writer: %w", err)
	}
	return nil
}

// DecryptStream decrypts r (age-encrypted for the matching recipient) into w
// using the identity. Authentication at the final chunk is part of the age
// format: truncated or tampered input errors here.
func DecryptStream(identity string, r io.Reader, w io.Writer) error {
	id, err := ParseIdentity(identity)
	if err != nil {
		return err
	}
	ar, err := age.Decrypt(r, id)
	if err != nil {
		return fmt.Errorf("start age decryption: %w", err)
	}
	if _, err := io.Copy(w, ar); err != nil {
		return fmt.Errorf("copy out of age reader: %w", err)
	}
	return nil
}
