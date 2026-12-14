package tool

import "testing"

// R103 · F152 follow-up: the /dev/null redirect detector missed a QUOTED target.
//
// hasDevNullRedirect skipped whitespace after the `>` operator and then tested
// the remainder with HasPrefix("/dev/null"). A quoted operand — `cmd
// 2>"/dev/null"`, `cmd 2>'/dev/null'` — therefore tested as a non-redirect, so
// windowsDevNullNotice stayed silent and the command went to PowerShell
// unrefused, where it fails with "Could not find a part of the path
// 'H:\dev\null'". That is exactly the symptom F152 set out to replace with an
// actionable message, and quoting a path is ordinary defensive shell style, not
// an exotic spelling.
//
// Both shells accept the bare, single-quoted and double-quoted forms, so the
// detector must treat all three as the same redirect. The literal uses
// (`echo "/dev/null"`) are still inside quotes and must keep working — the
// detector's whole reason for being quote-aware.
func TestR103DevNullRedirectQuotedTargetIsDetected(t *testing.T) {
	quoted := []string{
		`cmd 2>"/dev/null"`,
		`cmd 2>'/dev/null'`,
		`cmd 2>>"/dev/null"`,
		`cmd >"/dev/null"`,
		`cmd &>'/dev/null'`,
		`ls -la /d/srv 2>"/dev/null" || echo x`,
		`python x.py 2> "/dev/null"`,
		`cmd 2>'/dev/null' `,
	}
	for _, c := range quoted {
		if !hasDevNullRedirect(c) {
			t.Errorf("quoted redirect target not detected (F152 notice will not fire): %q", c)
		}
	}

	// The pre-existing cases must not regress in either direction.
	stillRedirects := []string{
		`cmd 2>/dev/null`,
		`cmd >/dev/null`,
		`cmd >>/dev/null`,
		`cmd &>/dev/null`,
		`cmd 2>&1 >/dev/null`,
		`cmd 2> /dev/null`,
		`echo a2>/dev/null`,
	}
	for _, c := range stillRedirects {
		if !hasDevNullRedirect(c) {
			t.Errorf("bare redirect regressed: %q", c)
		}
	}
	stillLiterals := []string{
		`echo "/dev/null"`,
		`grep -n '/dev/null' notes.txt`,
		`cat /dev/null`,
		`cmd >/dev/nullx`,
		`cmd 2>"/dev/nullx"`,
		`cmd 2>'/dev/nullx'`,
		`echo "quoted 2>/dev/null here"`,
		`echo 'it''s 2>/dev/null'`,
	}
	for _, c := range stillLiterals {
		if hasDevNullRedirect(c) {
			t.Errorf("false positive — this must stay runnable: %q", c)
		}
	}
}
