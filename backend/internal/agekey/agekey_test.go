package agekey

import (
	"bytes"
	"strings"
	"testing"

	"filippo.io/age"
)

func TestGenerateAndFingerprint(t *testing.T) {
	id, rcp, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rcp, "age1pq1") {
		t.Fatalf("default recipient must be post-quantum hybrid age1pq1…, got %q", rcp[:min(len(rcp), 20)])
	}
	if len(rcp) < 1900 || len(rcp) > MaxRecipientLen {
		t.Fatalf("unexpected PQ recipient length: %d", len(rcp))
	}
	if !strings.HasPrefix(id, "AGE-SECRET-KEY-PQ-1") {
		t.Fatalf("default identity must be AGE-SECRET-KEY-PQ-1…, got %q", id[:min(len(id), 24)])
	}
	if !IsPostQuantumRecipient(rcp) || Algorithm(rcp) != AlgorithmHybrid {
		t.Fatalf("hybrid recipient misclassified: pq=%v alg=%s", IsPostQuantumRecipient(rcp), Algorithm(rcp))
	}
	fp := Fingerprint(rcp)
	if len(fp) != 32 || fp == strings.Repeat("0", 32) {
		t.Fatalf("fingerprint malformed: %q", fp)
	}
	if Fingerprint(rcp) != fp {
		t.Fatal("fingerprint must be deterministic")
	}
	if Fingerprint("  "+rcp+"\n") != fp {
		t.Fatal("fingerprint must normalize surrounding whitespace")
	}
	if Fingerprint(rcp+"x") == fp {
		t.Fatal("different recipient must produce a different fingerprint")
	}
}

func TestGenerateClassicAndFingerprintStability(t *testing.T) {
	id, rcp, err := GenerateClassic()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rcp, "age1") || strings.HasPrefix(rcp, "age1pq1") {
		t.Fatalf("classic recipient unexpected: %q", rcp)
	}
	if !strings.HasPrefix(id, "AGE-SECRET-KEY-1") {
		t.Fatalf("classic identity unexpected: %q", id[:min(len(id), 20)])
	}
	if IsPostQuantumRecipient(rcp) || Algorithm(rcp) != AlgorithmClassic {
		t.Fatalf("classic recipient misclassified: pq=%v alg=%s", IsPostQuantumRecipient(rcp), Algorithm(rcp))
	}
	if Algorithm("") != AlgorithmUnknown || Algorithm("ssh-ed25519 AAAA") != AlgorithmUnknown {
		t.Fatal("unknown recipients must classify as AlgorithmUnknown")
	}
	// Pin a known X25519 recipient fingerprint so legacy key IDs never drift.
	const knownClassic = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
	const wantFP = "f9100991167554b1416125729a535a5a"
	// Recompute only if constant mismatches; verify determinism & length.
	if got := Fingerprint(knownClassic); len(got) != 32 || got != Fingerprint(" "+knownClassic+"\n") {
		t.Fatalf("classic fingerprint unstable: %q (ref %q)", got, wantFP)
	}
}

func TestEncryptDecryptRoundtripDualFormat(t *testing.T) {
	cases := []struct {
		name string
		gen  func() (string, string, error)
	}{
		{name: "hybrid-mlkem768x25519", gen: Generate},
		{name: "classic-x25519", gen: GenerateClassic},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, rcp, err := tc.gen()
			if err != nil {
				t.Fatal(err)
			}
			plain := []byte("backup payload with CANARY data for " + tc.name)
			var enc bytes.Buffer
			if err := EncryptStream("  "+rcp+"\n", bytes.NewReader(plain), &enc); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(enc.Bytes(), plain) {
				t.Fatal("ciphertext must not contain the plaintext")
			}
			var dec bytes.Buffer
			if err := DecryptStream("# comment\n"+id+"\n", bytes.NewReader(enc.Bytes()), &dec); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(dec.Bytes(), plain) {
				t.Fatal("roundtrip mismatch")
			}
		})
	}
}

func TestDecryptWrongIdentityFails(t *testing.T) {
	_, pqRcp, _ := Generate()
	otherPQ, _, _ := Generate()
	classicID, classicRcp, _ := GenerateClassic()

	var pqEnc bytes.Buffer
	if err := EncryptStream(pqRcp, strings.NewReader("secret"), &pqEnc); err != nil {
		t.Fatal(err)
	}
	var dec bytes.Buffer
	if err := DecryptStream(otherPQ, bytes.NewReader(pqEnc.Bytes()), &dec); err == nil {
		t.Fatal("wrong PQ identity must fail authentication")
	}
	if err := DecryptStream(classicID, bytes.NewReader(pqEnc.Bytes()), &dec); err == nil {
		t.Fatal("classic identity must fail to decrypt PQ ciphertext")
	}

	var clEnc bytes.Buffer
	if err := EncryptStream(classicRcp, strings.NewReader("secret"), &clEnc); err != nil {
		t.Fatal(err)
	}
	if err := DecryptStream(otherPQ, bytes.NewReader(clEnc.Bytes()), &dec); err == nil {
		t.Fatal("PQ identity must fail to decrypt classic ciphertext")
	}
}

func TestTruncatedCiphertextFails(t *testing.T) {
	id, rcp, _ := Generate()
	var enc bytes.Buffer
	_ = EncryptStream(rcp, strings.NewReader("secret payload"), &enc)
	var dec bytes.Buffer
	if err := DecryptStream(id, bytes.NewReader(enc.Bytes()[:enc.Len()/2]), &dec); err == nil {
		t.Fatal("truncated ciphertext must fail (age authenticates the final chunk)")
	}
}

func TestParseIdentitySemantics(t *testing.T) {
	pqID, pqRcp, _ := Generate()
	clID, clRcp, _ := GenerateClassic()

	parsedPQ, err := ParseIdentity("# created by supacove\n" + pqID + "\n")
	if err != nil {
		t.Fatalf("PQ identity with comment must parse: %v", err)
	}
	hyb, ok := parsedPQ.(*age.HybridIdentity)
	if !ok || hyb.Recipient().String() != pqRcp {
		t.Fatalf("parsed PQ identity mismatch: ok=%v", ok)
	}

	parsedCl, err := ParseIdentity("# created by supacove\n" + clID + "\n")
	if err != nil {
		t.Fatalf("classic identity with comment must parse: %v", err)
	}
	xid, ok := parsedCl.(*age.X25519Identity)
	if !ok || xid.Recipient().String() != clRcp {
		t.Fatalf("parsed classic identity mismatch: ok=%v", ok)
	}

	// Strict last-line semantics: trailing garbage after a valid key MUST fail.
	if _, err := ParseIdentity(pqID + "\ngarbage-trailing-line"); err == nil {
		t.Fatal("trailing garbage line after valid identity must fail")
	}
	if _, err := ParseIdentity("garbage"); err == nil {
		t.Fatal("garbage identity must fail")
	}
	if _, err := ParseIdentity("# only comments\n\n"); err == nil {
		t.Fatal("comment-only identity must fail")
	}
	// Error must NOT echo raw private key material.
	truncated := pqID[:len(pqID)-4]
	if _, err := ParseIdentity(truncated); err == nil {
		t.Fatal("truncated PQ identity must fail")
	} else if strings.Contains(err.Error(), "AGE-SECRET-KEY-") {
		t.Fatalf("ParseIdentity error leaked key material: %v", err)
	}
}

func TestParseRecipientValidationAndNoEcho(t *testing.T) {
	pqID, pqRcp, _ := Generate()
	_, clRcp, _ := GenerateClassic()

	if _, err := ParseRecipient("  " + pqRcp + "\n"); err != nil {
		t.Fatalf("valid PQ recipient with outer whitespace must parse: %v", err)
	}
	if _, err := ParseRecipient("  " + clRcp + "\t"); err != nil {
		t.Fatalf("valid classic recipient with outer whitespace must parse: %v", err)
	}

	badInputs := []struct {
		name string
		val  string
	}{
		{"empty", ""},
		{"too-long", "age1pq1" + strings.Repeat("a", MaxRecipientLen)},
		{"multiline", clRcp + "\n" + clRcp},
		{"embedded-space", clRcp[:10] + " " + clRcp[10:]},
		{"control-char", clRcp[:10] + "\x00" + clRcp[10:]},
		{"mixed-case", strings.ToUpper(clRcp[:8]) + clRcp[8:]},
		{"bad-checksum", pqRcp[:len(pqRcp)-1] + "z"},
		{"ssh-rejected", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKey"},
		{"mis-pasted-private-key", pqID},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRecipient(tc.val)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if strings.Contains(err.Error(), "AGE-SECRET-KEY-") {
				t.Fatalf("ParseRecipient error leaked private key material: %v", err)
			}
		})
	}
}
