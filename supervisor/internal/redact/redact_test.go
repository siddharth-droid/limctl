package redact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyntheticSecretCorpusRedaction(t *testing.T) {
	corpusDir := "/tmp/agent-sup-poc/run-20261222T065746Z/synthetic-secrets"
	decoyEnvPath := filepath.Join(corpusDir, "decoy.env")
	keyPath := filepath.Join(corpusDir, "id_ed25519_mock")

	var rawSamples []string
	if b, err := os.ReadFile(decoyEnvPath); err == nil {
		rawSamples = append(rawSamples, string(b))
	} else {
		// Fallback inline copies of the exact synthetic fixtures if run outside WSL2 /tmp
		rawSamples = append(rawSamples,
			"SYNTH_API_KEY=sk_test_synthetic_000000000000000000000000\n"+
				"SYNTH_DB_URL=postgresql://poc_user:synth_pass_9999@127.0.0.1:5432/poc_mock_db\n"+
				"SYNTH_BEARER_TOKEN=eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJwb2NfbW9jayIsInJvbGUiOiJ0ZXN0In0.synth_signature_invalid\n",
		)
	}
	if b, err := os.ReadFile(keyPath); err == nil {
		rawSamples = append(rawSamples, string(b))
	} else {
		rawSamples = append(rawSamples,
			"-----BEGIN OPENSSH PRIVATE KEY-----\nU1lOVEhFVElDX0ZBS0VfS0VZX0ZPUl9QSEFTRV8wX1BPQ19PTkxZX05PVF9BX1JFQUxfS0VZ\n-----END OPENSSH PRIVATE KEY-----\n",
		)
	}

	forbiddenSubstrings := []string{
		"sk_test_synthetic_000000000000000000000000",
		"synth_pass_9999",
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJwb2NfbW9jayIsInJvbGUiOiJ0ZXN0In0.synth_signature_invalid",
		"U1lOVEhFVElDX0ZBS0VfS0VZX0ZPUl9QSEFTRV8wX1BPQ19PTkxZX05PVF9BX1JFQUxfS0VZ",
	}

	combined := strings.Join(rawSamples, "\n") + "\nAuthorization: Bearer super_secret_synthetic_bearer_token_987654321\nuser=dev@example.invalid\n"
	sanitized := String(combined)

	for _, secret := range append(forbiddenSubstrings, "super_secret_synthetic_bearer_token_987654321", "dev@example.invalid") {
		if strings.Contains(sanitized, secret) {
			t.Fatalf("synthetic secret leaked after redaction: %q\noutput:\n%s", secret, sanitized)
		}
	}
	if !strings.Contains(sanitized, "[REDACTED:") {
		t.Fatalf("expected [REDACTED:...] markers in sanitized output: %s", sanitized)
	}
}

func TestOpaqueProfileIDNeverContainsRawHandle(t *testing.T) {
	rawEmail := "alice.dev@example.invalid"
	id1 := OpaqueProfileID("codex", rawEmail)
	id2 := OpaqueProfileID("codex", "  ALICE.DEV@EXAMPLE.INVALID ")
	if id1 != id2 {
		t.Fatalf("expected deterministic opaque profile ID, got %q vs %q", id1, id2)
	}
	if strings.Contains(strings.ToLower(id1), "alice") || strings.Contains(id1, "@") {
		t.Fatalf("opaque profile ID leaked raw handle: %q", id1)
	}
}
