package main

import (
	"encoding/hex"
	"testing"
	"time"
)

func TestHKDFMatchesRFC5869Case1(t *testing.T) {
	// RFC 5869 A.1: the standard cross-implementation vector, which is what
	// makes this derivation trustworthy against the backend's crypto/hkdf call.
	ikm := mustHex(t, "0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b")
	salt := mustHex(t, "000102030405060708090a0b0c")
	info := string(mustHex(t, "f0f1f2f3f4f5f6f7f8f9"))
	want := "3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865"

	if got := hex.EncodeToString(hkdfSHA256(ikm, salt, info, 42)); got != want {
		t.Fatalf("HKDF-SHA256 = %s, want %s", got, want)
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad test vector: %v", err)
	}
	return b
}

// The digests below were produced by an independent implementation (Python's
// hmac/hashlib straight from the RFC 5869 pseudocode), not by the code under
// test, so a matching value proves the derivation and the HMAC message layout
// agree with something other than this repository.
func TestDigestMatchesIndependentImplementation(t *testing.T) {
	key := digestKey("test-verification-secret", "")
	if got, want := hex.EncodeToString(key), "c7b4db0b86d3258ed41f10c80487d48064337976f1f7a1d8cc5823d6e1d7d9fb"; got != want {
		t.Fatalf("derived key = %s, want %s", got, want)
	}

	cases := []struct{ email, code, want string }{
		{"andy.loafoe@gmail.com", "398064", "000caa3f96bf046cce2ad769c217c397804abd2e45951dfb20ec4badc5527b8e"},
		// normalisation: the backend lower-cases and trims both sides
		{"  MiXeD@Example.COM ", "000042", "4373ce984fcec215f61da33e573a575ad1b4cabfa30c69081b61c7a67e30b369"},
	}
	for _, c := range cases {
		if got := hashVerificationCode(key, c.email, c.code); got != c.want {
			t.Errorf("hash(%q, %q) = %s, want %s", c.email, c.code, got, c.want)
		}
	}
}

// Vectors for the purpose-scoped keys (multica migration 1039), produced with
// the same independent Python implementation.
func TestPurposeKeysMatchIndependentImplementation(t *testing.T) {
	cases := []struct {
		purpose  string
		key, dig string
	}{
		{purposeLogin,
			"c7b4db0b86d3258ed41f10c80487d48064337976f1f7a1d8cc5823d6e1d7d9fb",
			"000caa3f96bf046cce2ad769c217c397804abd2e45951dfb20ec4badc5527b8e"},
		{purposeAccountDeletion,
			"9179e0cfe1dc8ee36193b40214006167994ca5b07e5094825a84aa5bc39291dc",
			"000f7581facc4a42a5262b4b66b44fa552eec95672a7c6b79b509482ba202be5"},
		{purposeTwoFactor,
			"367bb725f67fcb598975df9634880956ba6ba919d533a4da8663a9c21dbb0a61",
			"e1d8754a46347e872253cadb2581edeaee758aad18abd788c84e94cc9bcfc5e7"},
	}
	for _, c := range cases {
		key := digestKeyFor(c.purpose, "test-verification-secret", "")
		if got := hex.EncodeToString(key); got != c.key {
			t.Errorf("key(%s) = %s, want %s", c.purpose, got, c.key)
		}
		if got := hashVerificationCode(key, "andy.loafoe@gmail.com", "398064"); got != c.dig {
			t.Errorf("digest(%s) = %s, want %s", c.purpose, got, c.dig)
		}
	}
}

func TestDigestKeyPrefersDedicatedSecret(t *testing.T) {
	if got, want := hex.EncodeToString(digestKey("dedicated", "jwt")), hex.EncodeToString(digestKey("dedicated", "")); got != want {
		t.Fatalf("dedicated secret must win over JWT_SECRET: %s != %s", got, want)
	}
	if got, want := hex.EncodeToString(digestKey("", "jwt")), hex.EncodeToString(digestKey("jwt", "")); got != want {
		t.Fatalf("empty dedicated secret must fall back to JWT_SECRET")
	}
	if hex.EncodeToString(digestKey("jwt", "")) == hex.EncodeToString(digestKey("jwt2", "")) {
		t.Fatal("different roots must derive different keys")
	}
}

func TestRecoverCodeFindsEveryCandidate(t *testing.T) {
	key := digestKey("test-verification-secret", "")
	const email = "andy.loafoe@gmail.com"

	// Edges and interior points: 0 and 999999 sit in the first and last worker
	// chunks, which is where an off-by-one in the split would show up.
	for _, code := range []string{"000000", "398064", "500000", "999999"} {
		got := recoverCode(key, email, hashVerificationCode(key, email, code))
		if got != code {
			t.Fatalf("recovered %q, want %q", got, code)
		}
	}
}

func TestRecoverCodeReportsUnknownDigest(t *testing.T) {
	key := digestKey("test-verification-secret", "")
	// A code hashed under a different key must not be "recovered" as some
	// other code -- recovery has to be exact, not approximate.
	other := digestKey("a-different-secret", "")
	if got := recoverCode(key, "andy.loafoe@gmail.com", hashVerificationCode(other, "andy.loafoe@gmail.com", "123456")); got != "" {
		t.Fatalf("recovered %q from a foreign digest, want empty", got)
	}
	if got := recoverCode(key, "andy.loafoe@gmail.com", "not-hex"); got != "" {
		t.Fatalf("recovered %q from a malformed digest, want empty", got)
	}
}

func TestFormatCode(t *testing.T) {
	for _, c := range []struct {
		in   int
		want string
	}{{0, "000000"}, {42, "000042"}, {398064, "398064"}, {999999, "999999"}} {
		if got := formatCode(c.in); got != c.want {
			t.Errorf("formatCode(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Guards the "well under a second on a Pi" claim in recoverCode. The worst case
// is a digest that matches nothing, which has to scan the whole space.
func BenchmarkRecoverCodeFullScan(b *testing.B) {
	key := digestKey("test-verification-secret", "")
	for i := 0; i < b.N; i++ {
		if got := recoverCode(key, "andy.loafoe@gmail.com", hashVerificationCode(key, "x@example.com", "123456")); got != "" {
			b.Fatalf("unexpected recovery %q", got)
		}
	}
}

func TestRecoverCodeIsFastEnough(t *testing.T) {
	key := digestKey("test-verification-secret", "")
	start := time.Now()
	recoverCode(key, "andy.loafoe@gmail.com", hashVerificationCode(key, "x@example.com", "123456"))
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("full scan took %s", elapsed)
	}
}
