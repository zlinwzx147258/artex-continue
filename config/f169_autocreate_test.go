package config

// F169 · regression net for config.AutoCreateDatabase (the F158 fail-closed opt-in).
//
// R111 §7 found that F158 changed the *startup default* — a missing database is now
// reported instead of silently conjured — while shipping zero tests: `grep -rn
// "AutoCreateDatabase|ARTEX_PG_AUTO_CREATE" --include=*_test.go` matched nothing.
// The behaviour therefore rested on the code reading correctly, with no net to catch
// a later "convenience" edit that widens the truthy set (the obvious mistake: adding
// "yes"/"on" because every other tool accepts them).
//
// What is pinned here:
//   - the accepted truthy set is EXACTLY "1" and "true" (case-insensitive, trimmed);
//   - everything else that is non-blank means FALSE even when the config file opts
//     in — an explicit falsy/unknown env value must be able to veto the file;
//   - precedence env > file > false.
//
// ⚠️ Every case sets ARTEX_PG_AUTO_CREATE explicitly via t.Setenv. The ambient
// environment of a dev box or CI job can carry this variable, and without the
// explicit set the "default is false" cases would test the runner, not the code.

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// f169WriteConfig writes a config file and points ARTEX_CONFIG at it, so Load()
// cannot pick up the repository's real config.json (which lives in the package's
// parent directory and is not found from config/, but pinning it removes the doubt).
func f169WriteConfig(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_CONFIG", path)
}

// TestF169AutoCreateTruthyValues pins the accepted truthy vocabulary. It is
// deliberately narrow: "1" and "true" only. The failure mode this guards is a
// later edit that accepts "yes"/"on"/"y" and thereby switches database creation ON
// for someone whose deployment template happens to set AUTO_CREATE=on.
func TestF169AutoCreateTruthyValues(t *testing.T) {
	// The file does NOT opt in, so a true result can only come from the env var.
	f169WriteConfig(t, `{}`)

	for _, raw := range []string{"1", "true", "TRUE", "True", "tRuE", " 1 ", "\ttrue\n", " true "} {
		t.Run("truthy_"+raw, func(t *testing.T) {
			t.Setenv("ARTEX_PG_AUTO_CREATE", raw)
			if !AutoCreateDatabase() {
				t.Errorf("AutoCreateDatabase() = false for env %q, want true (accepted truthy set is \"1\"/\"true\")", raw)
			}
		})
	}
}

// TestF169AutoCreateFalsyValues pins the fail-closed side. The config file DOES opt
// in here, so every entry below is an env value that must be able to veto it.
//
// "yes" and "on" are the interesting entries: they are the values a "helpful"
// parser accepts, and F158 deliberately does not. "0"/"false" are the ordinary
// ones. What "false" must NOT mean is "unset, so ask the file" — that would make
// the env var unable to turn creation off, which is the wrong direction for a
// security-relevant default.
func TestF169AutoCreateFalsyValues(t *testing.T) {
	f169WriteConfig(t, `{"database":{"auto_create":true}}`)

	// ⚠️ Whitespace-only values (" ", "\t") are deliberately NOT in this list: they
	// TrimSpace to "" and take the `case "":` branch, which defers to the file. That
	// is a real gap in the fail-closed story, and it is pinned separately in
	// TestF169AutoCreateWhitespaceOnlyEnvDefersToConfig.
	for _, raw := range []string{"0", "false", "FALSE", "False", "no", "off", "yes", "on", "y", "t", "2", "true1", "1true", "垃圾", "-1", "nil", "null"} {
		t.Run("falsy_"+raw, func(t *testing.T) {
			t.Setenv("ARTEX_PG_AUTO_CREATE", raw)
			got := AutoCreateDatabase()
			if got {
				t.Errorf("AutoCreateDatabase() = true for env %q with auto_create=true in the file, "+
					"want false — a non-truthy env value must veto the file (fail-closed)", raw)
			}
		})
	}
}

// TestF169AutoCreateBlankEnvDefersToConfig documents the actual behaviour of a SET
// BUT BLANK env var.
//
// ⚠️ Doc/behaviour mismatch, reported rather than "fixed" (F169 report §7): the
// function doc says "Anything else — including an unparseable value and the empty
// string — means false", but `case "":` falls through to `return Load()...`, so a
// blank env var DEFERS TO THE CONFIG FILE. With `database.auto_create=true` in
// config.json and `ARTEX_PG_AUTO_CREATE=` (a very normal thing for a deployment
// template or `docker run -e` to produce) database creation stays ON, which the doc
// says cannot happen. The inline comment at `case "":` agrees with the code, so the
// two comments contradict each other; the code is the one pinned here.
//
// Not changed here because config/config.go is shared and the safer question
// ("should a blank env var veto the file?") is a policy call for the owner, not a
// silent edit inside a test-hardening task.
func TestF169AutoCreateBlankEnvDefersToConfig(t *testing.T) {
	// "" and the whitespace-only forms all TrimSpace to "" and take the same branch,
	// so they are pinned together: keeping " " out of the falsy set above is only
	// correct if this is what " " really does.
	for _, raw := range []string{"", " ", "\t", "\n", "   \t\n "} {
		t.Run("blank_"+strconv.Quote(raw), func(t *testing.T) {
			f169WriteConfig(t, `{"database":{"auto_create":true}}`)
			t.Setenv("ARTEX_PG_AUTO_CREATE", raw)

			if !AutoCreateDatabase() {
				t.Errorf("AutoCreateDatabase() = false with env %q and auto_create=true in the file; "+
					"the implementation's `case \"\":` defers to the config file, so the function doc "+
					"(which claims the empty string means false) does not describe the code", raw)
			}
		})
	}
}

// TestF169AutoCreateBlankEnvDoesNotOptInByItself is the other half of the blank case
// and the one that matters for fail-closed: a blank env var must not be able to TURN
// CREATION ON on its own. It takes the "defer to file" branch, and with the file
// silent that resolves to false. If someone later changes `case "":` to `return true`
// — a plausible misreading of "blank means the default" — this fails.
func TestF169AutoCreateBlankEnvDoesNotOptInByItself(t *testing.T) {
	for _, raw := range []string{"", " ", "\t", "\n"} {
		t.Run("blank_"+strconv.Quote(raw), func(t *testing.T) {
			f169WriteConfig(t, `{}`)
			t.Setenv("ARTEX_PG_AUTO_CREATE", raw)

			if AutoCreateDatabase() {
				t.Errorf("AutoCreateDatabase() = true for blank env %q with a silent config file, "+
					"want false — a blank value must never switch creation ON", raw)
			}
		})
	}
}

// TestF169AutoCreateDefaultIsFalse is the whole point of F158: with nothing set
// anywhere, creation is OFF. Absent file(key) + absent env is the shipped default.
func TestF169AutoCreateDefaultIsFalse(t *testing.T) {
	f169WriteConfig(t, `{}`)
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")

	if AutoCreateDatabase() {
		t.Fatal("AutoCreateDatabase() = true by default — fail-closed default is lost; a mistyped dbname would silently create a new database again")
	}
}

// TestF169AutoCreateDefaultIsFalseWhenConfigAbsent also covers the "no config file at
// all" path (Load returns a zero Config), which is what a bare `artex.exe` sees.
func TestF169AutoCreateDefaultIsFalseWhenConfigAbsent(t *testing.T) {
	t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")

	if AutoCreateDatabase() {
		t.Fatal("AutoCreateDatabase() = true with no config file and no env var, want false")
	}
}

// TestF169AutoCreateFileOptIn covers precedence step 2: config file only.
func TestF169AutoCreateFileOptIn(t *testing.T) {
	for _, body := range []string{
		`{"database":{"auto_create":true}}`,
		`{"database":{"auto_create":true,"dbname":"whatever"}}`,
	} {
		t.Run(body, func(t *testing.T) {
			f169WriteConfig(t, body)
			t.Setenv("ARTEX_PG_AUTO_CREATE", "")
			if !AutoCreateDatabase() {
				t.Errorf("auto_create=true in %s did not opt in", body)
			}
		})
	}
}

// TestF169AutoCreateFileFalseIsFalse covers explicit false in the file.
func TestF169AutoCreateFileFalseIsFalse(t *testing.T) {
	f169WriteConfig(t, `{"database":{"auto_create":false}}`)
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")

	if AutoCreateDatabase() {
		t.Error("explicit auto_create=false in the file did not stay false")
	}
}

// TestF169AutoCreateEnvBeatsFile pins the precedence order in both directions, which
// is what makes the env var usable as an emergency override:
//
//	env truthy  + file false ⇒ true   (operator forces creation on for one launch)
//	env falsy   + file true  ⇒ false  (operator forces creation off — the direction
//	                                   that matters when the file was set months ago)
func TestF169AutoCreateEnvBeatsFile(t *testing.T) {
	t.Run("env_on_beats_file_off", func(t *testing.T) {
		f169WriteConfig(t, `{"database":{"auto_create":false}}`)
		t.Setenv("ARTEX_PG_AUTO_CREATE", "1")
		if !AutoCreateDatabase() {
			t.Error("ARTEX_PG_AUTO_CREATE=1 did not override auto_create=false in the file")
		}
	})
	t.Run("env_off_beats_file_on", func(t *testing.T) {
		f169WriteConfig(t, `{"database":{"auto_create":true}}`)
		t.Setenv("ARTEX_PG_AUTO_CREATE", "0")
		if AutoCreateDatabase() {
			t.Error("ARTEX_PG_AUTO_CREATE=0 did not override auto_create=true in the file")
		}
	})
}

// TestF169AutoCreateMalformedConfigFileIsFalse: a config file that does not parse
// yields a zero Config (Load's documented contract), so a broken file cannot opt in
// by accident. Worth pinning because Load deliberately returns the zero value rather
// than an error, and "zero value" is exactly the fail-closed answer.
func TestF169AutoCreateMalformedConfigFileIsFalse(t *testing.T) {
	f169WriteConfig(t, `{"database":{"auto_create":true,,}}`)
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")

	if AutoCreateDatabase() {
		t.Error("a syntactically broken config file opted in to database creation; Load's zero-config contract is the fail-closed answer")
	}
}
