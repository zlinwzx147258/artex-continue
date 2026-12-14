package config

// F153 tests for the integrity policy config key.
//
// The key is platform-independent (so a shared config.json parses off Windows); what is
// tested here is parsing and the env-over-file precedence, not any platform behaviour.

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIntegrityFromConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"integrity":"low"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_CONFIG", path)
	t.Setenv("ARTEX_INTEGRITY", "")

	if got := Integrity(); got != "low" {
		t.Errorf("Integrity() = %q, want %q", got, "low")
	}
}

// Env must win over the file, matching the precedence every other key in this package
// uses (ARTEX_SKILL_DIR, ARTEX_PG_DSN).
func TestIntegrityEnvOverridesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"integrity":"low"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_CONFIG", path)
	t.Setenv("ARTEX_INTEGRITY", "medium")

	if got := Integrity(); got != "medium" {
		t.Errorf("Integrity() = %q, want %q (env must take precedence)", got, "medium")
	}
}

// Absent everywhere ⇒ empty string, which the caller reads as "current"/no-op. The
// parser is intentionally NOT here: config.go must not reject values, so that the
// platform-specific vocabulary stays in one place.
func TestIntegrityAbsentIsEmpty(t *testing.T) {
	t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("ARTEX_INTEGRITY", "")

	if got := Integrity(); got != "" {
		t.Errorf("Integrity() = %q, want empty (meaning: leave the process alone)", got)
	}
}

// A whitespace-only value is treated as unset rather than as an invalid policy.
func TestIntegrityWhitespaceIsEmpty(t *testing.T) {
	t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("ARTEX_INTEGRITY", "   ")

	if got := Integrity(); got != "" {
		t.Errorf("Integrity() = %q, want empty", got)
	}
}

// The accessor must return the value verbatim, including an unknown one: validation
// belongs to the caller, which can report it (a silent drop would mean a typo in a
// security setting quietly does nothing).
func TestIntegrityReturnsUnknownValueVerbatim(t *testing.T) {
	t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("ARTEX_INTEGRITY", "bogus")

	if got := Integrity(); got != "bogus" {
		t.Errorf("Integrity() = %q, want %q", got, "bogus")
	}
}
