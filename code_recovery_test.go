package main

import (
	"strings"
	"testing"
)

func newTestConfig(t *testing.T) *config {
	t.Helper()
	return &config{
		dedicatedSecret: "test-verification-secret",
		telegramChats:   map[string][]string{"andy.loafoe@gmail.com": {"2782327"}},
	}
}

// The 0.14.0 shape: no plaintext in the payload, only the digest.
func TestCodeForRecoversFromDigest(t *testing.T) {
	cfg := newTestConfig(t)
	const email = "andy.loafoe@gmail.com"
	digest := hashVerificationCode(digestKeyFor(purposeLogin, cfg.dedicatedSecret, ""), email, "398064")

	code, err := cfg.codeFor(verificationPayload{Email: email, CodeHash: digest})
	if err != nil {
		t.Fatalf("codeFor: %v", err)
	}
	if code != "398064" {
		t.Fatalf("codeFor = %q, want 398064", code)
	}
}

// Purpose-scoped codes (multica 0.19.x, migration 1039): the digest is keyed by
// the row's purpose, so codeFor must derive the matching key. This is the
// passkey/two-step setup flow that was silently dropped before the relay knew
// about purposes.
func TestCodeForRecoversPerPurposeDigest(t *testing.T) {
	cfg := newTestConfig(t)
	const email = "andy.loafoe@gmail.com"
	for _, purpose := range []string{purposeLogin, purposeAccountDeletion, purposeTwoFactor} {
		digest := hashVerificationCode(digestKeyFor(purpose, cfg.dedicatedSecret, ""), email, "398064")
		code, err := cfg.codeFor(verificationPayload{Email: email, CodeHash: digest, Purpose: purpose})
		if err != nil {
			t.Fatalf("codeFor(%s): %v", purpose, err)
		}
		if code != "398064" {
			t.Fatalf("codeFor(%s) = %q, want 398064", purpose, code)
		}
	}
}

// A digest made under one purpose must not open under another.
func TestCodeForRejectsWrongPurpose(t *testing.T) {
	cfg := newTestConfig(t)
	const email = "andy.loafoe@gmail.com"
	digest := hashVerificationCode(digestKeyFor(purposeTwoFactor, cfg.dedicatedSecret, ""), email, "398064")

	if _, err := cfg.codeFor(verificationPayload{Email: email, CodeHash: digest, Purpose: purposeLogin}); err == nil {
		t.Fatal("expected login purpose to reject a two_factor digest")
	}
	if code, err := cfg.codeFor(verificationPayload{Email: email, CodeHash: digest, Purpose: purposeTwoFactor}); err != nil || code != "398064" {
		t.Fatalf("two_factor purpose = (%q, %v), want 398064", code, err)
	}
}

// An empty or unknown purpose must behave like login, matching the backend's
// HashVerificationCodeFor default branch.
func TestCodeForDefaultsUnknownPurposeToLogin(t *testing.T) {
	cfg := newTestConfig(t)
	const email = "andy.loafoe@gmail.com"
	digest := hashVerificationCode(digestKeyFor(purposeLogin, cfg.dedicatedSecret, ""), email, "123456")
	for _, purpose := range []string{"", "something_new"} {
		code, err := cfg.codeFor(verificationPayload{Email: email, CodeHash: digest, Purpose: purpose})
		if err != nil || code != "123456" {
			t.Fatalf("purpose %q = (%q, %v), want 123456", purpose, code, err)
		}
	}
}

// The pre-0.14 shape still has to relay, because a `helm rollback` is a
// legitimate response to a bad release and this binary will already be running.
func TestCodeForPrefersPlaintext(t *testing.T) {
	cfg := newTestConfig(t)
	code, err := cfg.codeFor(verificationPayload{Email: "andy.loafoe@gmail.com", Code: "123456", CodeHash: "ignored"})
	if err != nil {
		t.Fatalf("codeFor: %v", err)
	}
	if code != "123456" {
		t.Fatalf("codeFor = %q, want the plaintext 123456", code)
	}
}

func TestCodeForRejectsForeignKey(t *testing.T) {
	cfg := newTestConfig(t)
	other := digestKey("a-different-secret", "")
	digest := hashVerificationCode(other, "andy.loafoe@gmail.com", "398064")

	if _, err := cfg.codeFor(verificationPayload{Email: "andy.loafoe@gmail.com", CodeHash: digest}); err == nil {
		t.Fatal("expected an error for a digest made with a different key")
	} else if !strings.Contains(err.Error(), "not the one the backend hashed with") {
		t.Fatalf("error should name the misconfiguration, got: %v", err)
	}
}

func TestCodeForRejectsEmptyPayload(t *testing.T) {
	cfg := newTestConfig(t)
	if _, err := cfg.codeFor(verificationPayload{Email: "andy.loafoe@gmail.com"}); err == nil {
		t.Fatal("expected an error when there is neither code nor code_hash")
	}
}

// A missing key must fail at startup rather than dropping every login while the
// pod reports healthy -- that is exactly the silent failure this change fixes.
func TestValidateRequiresDigestKey(t *testing.T) {
	cfg := &config{
		pgPassword:    "pw",
		telegramToken: "token",
		telegramChats: map[string][]string{"andy.loafoe@gmail.com": {"1"}},
	}
	err := cfg.validate()
	if err == nil {
		t.Fatal("expected validate to fail without a digest key")
	}
	if !strings.Contains(err.Error(), "MULTICA_VERIFICATION_CODE_SECRET") {
		t.Fatalf("error must name the missing variable, got: %v", err)
	}
}

func TestLoadConfigDerivesFromJWTFallback(t *testing.T) {
	t.Setenv("PGPASSWORD", "pw")
	t.Setenv("TELEGRAM_BOT_TOKEN", "token")
	t.Setenv("TELEGRAM_CHAT_MAP", `{"andy.loafoe@gmail.com":"1"}`)
	t.Setenv("MULTICA_VERIFICATION_CODE_SECRET", "")
	t.Setenv("JWT_SECRET", "jwt-only")

	cfg, err := loadConfig("verification_code", defaultChannel)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got, want := cfg.keySource(), "JWT_SECRET (no dedicated secret configured -- set MULTICA_VERIFICATION_CODE_SECRET)"; got != want {
		t.Fatalf("keySource = %q, want %q", got, want)
	}
	// And the fallback still opens a digest made from JWT_SECRET, which is what
	// a deployment that has not set the dedicated secret relies on.
	digest := hashVerificationCode(digestKey("", "jwt-only"), "andy.loafoe@gmail.com", "654321")
	if code, err := cfg.codeFor(verificationPayload{Email: "andy.loafoe@gmail.com", CodeHash: digest}); err != nil || code != "654321" {
		t.Fatalf("codeFor via JWT fallback = (%q, %v), want 654321", code, err)
	}
}

func TestLoadConfigPrefersDedicatedSecret(t *testing.T) {
	t.Setenv("PGPASSWORD", "pw")
	t.Setenv("TELEGRAM_BOT_TOKEN", "token")
	t.Setenv("TELEGRAM_CHAT_MAP", `{"andy.loafoe@gmail.com":"1"}`)
	t.Setenv("MULTICA_VERIFICATION_CODE_SECRET", "dedicated")
	t.Setenv("JWT_SECRET", "jwt-only")

	cfg, err := loadConfig("verification_code", defaultChannel)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	digest := hashVerificationCode(digestKey("dedicated", ""), "andy.loafoe@gmail.com", "000001")
	if code, err := cfg.codeFor(verificationPayload{Email: "andy.loafoe@gmail.com", CodeHash: digest}); err != nil || code != "000001" {
		t.Fatalf("codeFor = (%q, %v), want 000001", code, err)
	}
	if got := cfg.keySource(); !strings.Contains(got, "dedicated") {
		t.Fatalf("keySource = %q, want the dedicated secret", got)
	}
}
