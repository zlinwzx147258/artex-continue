package tool

// F257/R309: the two ways a user's ripgrep config file could leak a raw \x1f into
// text the model reads.
//
// R309 found that with showLines=false the tool never passed --no-line-number, and
// never set cmd.Env. ripgrep reads the file named by RIPGREP_CONFIG_PATH on its
// own, so a config carrying --line-number would make rg print
// "path<sep><line><sep>content" (TWO separators) while F242's rgLinePath counts a
// single header separator for lineNums=false — the second \x1f would survive to
// the model. A config carrying --color=always is the same class of corruption.
//
// The fix has three independent legs, each pinned here against the REAL production
// argv/env (rgArgs / rgEnv), never a hand-rolled copy — a test-local argv could
// pass while the shipped command line still leaked:
//   1. --no-config on the argv (primary);
//   2. --no-line-number explicitly when showLines is false;
//   3. cmd.Env blanking RIPGREP_CONFIG_PATH (belt and suspenders).

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func f257NeedRg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not installed — skipping the ripgrep-backed path")
	}
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
}

func f257Write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// f257Run drives the PRODUCTION path end to end — runWithRipgrep builds argv,
// sets cmd.Env and parses — so a regression in any of the three legs makes the
// assertion below fail. Returns the model-visible text.
func f257Run(t *testing.T, dir, pattern string, showLines bool, maxFiles int) string {
	t.Helper()
	res, ok := runWithRipgrep(context.Background(), "rg", ripgrepReq{
		pattern: pattern, mode: "content", showLines: showLines,
		root: dir, maxDepth: 20, maxFiles: maxFiles,
	}, &ToolContext{WorkingDir: dir})
	if !ok {
		t.Fatal("runWithRipgrep reported failure")
	}
	return res.Flatten()
}

func f257Has(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// Scenario ①argv: the production argv itself must carry --no-config always, and
// --no-line-number exactly when showLines is false. This is the leg that RED
// cannot fake.
func TestF257ArgvContract(t *testing.T) {
	base := ripgrepReq{pattern: "x", mode: "content", root: ".", maxDepth: 20}

	off := rgArgs(base, true, ".")
	if !f257Has(off, "--no-config") {
		t.Errorf("argv missing --no-config: %v", off)
	}
	if f257Has(off, "-n") {
		t.Errorf("showLines=false argv must not request -n: %v", off)
	}
	if !f257Has(off, "--no-line-number") {
		t.Errorf("showLines=false argv missing explicit --no-line-number: %v", off)
	}

	on := base
	on.showLines = true
	onArgs := rgArgs(on, true, ".")
	if !f257Has(onArgs, "-n") {
		t.Errorf("showLines=true argv must request -n: %v", onArgs)
	}
	if !f257Has(onArgs, "--no-config") {
		t.Errorf("showLines=true argv missing --no-config: %v", onArgs)
	}
}

// Scenario ①: a hostile config injecting --line-number and --color=always must
// not reach the child. showLines=false must yield a single header separator and
// no ANSI; any surviving \x1f would be the R309 leak.
func TestF257ConfigPathLeakClosed(t *testing.T) {
	f257NeedRg(t)
	conf := filepath.Join(t.TempDir(), "rg.conf")
	if err := os.WriteFile(conf, []byte("--line-number\n--color=always\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIPGREP_CONFIG_PATH", conf)

	dir := t.TempDir()
	f257Write(t, dir, "a.txt", "hello world\n")

	got := f257Run(t, dir, "hello", false, 60)
	if strings.ContainsAny(got, "\x1f\x1e") {
		t.Errorf("showLines=false: raw sentinel leaked to model: %q", got)
	}
	if strings.Contains(got, "\x1b") {
		t.Errorf("showLines=false: ANSI colour leaked from config: %q", got)
	}
	if !strings.Contains(got, "hello world") {
		t.Errorf("showLines=false: match missing: %q", got)
	}

	gotN := f257Run(t, dir, "hello", true, 60)
	if strings.ContainsAny(gotN, "\x1f\x1e") {
		t.Errorf("showLines=true: raw sentinel leaked: %q", gotN)
	}
	if !strings.Contains(gotN, ":1:") {
		t.Errorf("showLines=true: line number missing: %q", gotN)
	}
}

// Scenario ③: with NO RIPGREP_CONFIG_PATH the behaviour is unchanged.
func TestF257NoConfigPathUnchanged(t *testing.T) {
	f257NeedRg(t)
	os.Unsetenv("RIPGREP_CONFIG_PATH")
	dir := t.TempDir()
	f257Write(t, dir, "a.txt", "alpha\nmatch line\n")
	for _, showLines := range []bool{true, false} {
		got := f257Run(t, dir, "match", showLines, 60)
		if strings.ContainsAny(got, "\x1f\x1e") {
			t.Errorf("showLines=%v: sentinel leaked without config: %q", showLines, got)
		}
		if !strings.Contains(got, "match line") {
			t.Errorf("showLines=%v: match missing: %q", showLines, got)
		}
	}
}

// Scenario ⑤: --no-config must also neutralise config options that --color never
// does NOT cover. A config --replace= rewrites the match text itself; without
// --no-config the model would read the substituted string as if it were file
// content. (--color=always alone is already held off by "--color never".)
func TestF257ConfigReplaceNeutralised(t *testing.T) {
	f257NeedRg(t)
	conf := filepath.Join(t.TempDir(), "rg.conf")
	if err := os.WriteFile(conf, []byte("--replace=HACKED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIPGREP_CONFIG_PATH", conf)

	dir := t.TempDir()
	f257Write(t, dir, "a.txt", "hello world\n")
	got := f257Run(t, dir, "hello", false, 60)
	if strings.Contains(got, "HACKED") {
		t.Errorf("config --replace leaked into output: %q", got)
	}
	if !strings.Contains(got, "hello world") {
		t.Errorf("real content missing: %q", got)
	}
}

// Scenario ④: rgEnv strips the variable (any case spelling) and the blanked child
// env disables config loading even independent of --no-config.
func TestF257EnvSanitised(t *testing.T) {
	f257NeedRg(t)
	conf := filepath.Join(t.TempDir(), "rg.conf")
	if err := os.WriteFile(conf, []byte("--line-number\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := rgEnv([]string{"PATH=x", "RIPGREP_CONFIG_PATH=" + conf, "Ripgrep_Config_Path=" + conf})
	found := 0
	for _, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), "RIPGREP_CONFIG_PATH=") {
			found++
			if kv != "RIPGREP_CONFIG_PATH=" {
				t.Errorf("surviving entry %q is not the blanked form", kv)
			}
		}
	}
	if found != 1 {
		t.Fatalf("expected exactly one blanked RIPGREP_CONFIG_PATH entry, got %d: %v", found, env)
	}

	rg, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("rg not installed")
	}
	dir := t.TempDir()
	f257Write(t, dir, "a.txt", "hello\n")
	cmd := exec.Command(rg, "--no-heading", "--no-line-number", "-e", "hello", "--", ".")
	cmd.Dir = dir
	cmd.Env = rgEnv([]string{"PATH=" + os.Getenv("PATH"), "RIPGREP_CONFIG_PATH=" + conf})
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rg: %v", err)
	}
	if strings.Contains(string(out), "1:") {
		t.Errorf("blanked env did not disable config: %q", string(out))
	}
}
