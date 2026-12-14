package tool

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// Ripgrep integration: the Grep tool prefers the ripgrep binary when available
// (faster, .gitignore-aware, full ripgrep syntax) and falls back to the pure-Go
// implementation otherwise. Resolution runs once:
//
//  1. an `rg` already on PATH is used as-is;
//  2. otherwise a best-effort `npm install -g @vscode/ripgrep` MAY run, but ONLY
//     with an explicit opt-in (F279 — see the env controls below);
//  3. on any failure — no npm, install forbidden, install error, binary not found
//     — the pure-Go grep is used, so search always works.
//
// Env controls:
//   - NORMA_DISABLE_RIPGREP=1        force the pure-Go implementation (also used by tests)
//   - NORMA_RIPGREP_NO_INSTALL=1     use an existing rg but never auto-install
//   - NORMA_RIPGREP_ALLOW_INSTALL=1  the ONLY way to permit installing ripgrep
//
// F279 changed the DEFAULT of the install step, and that default is the whole
// point of this file's contract. It used to install unless NORMA_RIPGREP_NO_INSTALL
// happened to be set, which means the safe state required an operator to remember
// something; the unsafe state was what you got by doing nothing. F272 then wired
// EnsureRipgrep into cmd/artex/main.go, moving that install from the first Grep to
// BOOT — so "doing nothing" became a network call on every start. The production
// host was on exactly that path: both variables empty, and one stray '"' in PATH
// hid rg, npm and node from exec.LookPath (F272's robustLookPath recovers them,
// but only after the default branch was already reachable).
//
// The default is now INVERTED: installing requires consent. Installing a global
// npm package is a side effect on a machine this program does not own, it reaches
// the network, and it is a supply-chain surface — for a tool whose only fallback
// is a working pure-Go implementation, no unattended default may do that. An
// existing rg is still USED (forbidding install must never forbid use), and the
// degradation path is unchanged: search works either way.

var (
	rgOnce     sync.Once
	rgResolved string
)

// RipgrepPath returns the resolved ripgrep binary path, or "" when the pure-Go
// grep should be used. The heavy resolution (detect + optional npm install) runs
// at most once per process.
func RipgrepPath() string {
	if os.Getenv("NORMA_DISABLE_RIPGREP") != "" {
		return ""
	}
	rgOnce.Do(func() { rgResolved = resolveRipgrep() })
	return rgResolved
}

// EnsureRipgrep warms ripgrep resolution so the cost (including a possible npm
// install, which F279 now requires an explicit opt-in for) is paid at startup
// rather than on the first Grep call.
//
// F272/R323: R323 reported "zero production call sites (new unwired item)". That
// was true of THIS symbol, but the conclusion drawn from it — "rg is never
// guaranteed, so production rg is broken" — does not follow, for two reasons.
//
// Honest call graph, established by reading the code rather than the symbol:
//
//   - Grep does NOT need this function: search.go calls RipgrepPath() on every
//     call, which resolves through the same sync.Once. So ripgrep was never
//     "unwired" — it was resolved lazily on first use, just not eagerly.
//   - The real production defect was inside resolution, not at the call site:
//     exec.LookPath was defeated by a malformed PATH segment (see robustLookPath).
//
// What this function ADDS is therefore narrow and stated plainly:
//
//   - Eagerness: pays the one-time cost (including a possible npm install) before
//     the first Grep, so a slow resolve cannot land inside a tool call.
//   - Observability: one log line recording whether rg was found, and WHY not.
//     Resolution used to fail completely silently — that is what let a broken rg
//     look identical to a working one.
//
// It is safe to call once at boot and MUST NOT block or fatal: resolution has a
// bounded, non-fatal contract and the Go implementation is always the fallback.
func EnsureRipgrep() string {
	rg := RipgrepPath()
	if rg != "" {
		log.Printf("[grep] ripgrep: %s", rg)
		return rg
	}
	// Log the degraded state explicitly. Silence here is what made the earlier
	// defect invisible; a user seeing this line knows Grep fell back to the pure-Go
	// walk (slower, and without rg's .gitignore handling).
	//
	// F279: the last branch used to say "npm install failed" unconditionally. On a
	// host that never attempted an install — now the DEFAULT — that sentence is a
	// lie, and it is the kind of lie that hides whether the machine reached the
	// network. Each branch now reports the install policy as a fact: forbidden
	// unless a human opted in.
	switch {
	case os.Getenv("NORMA_DISABLE_RIPGREP") != "":
		log.Printf("[grep] ripgrep disabled by NORMA_DISABLE_RIPGREP — using the pure-Go walk")
	case ripgrepInstallForbidden():
		log.Printf("[grep] ripgrep not found on PATH; auto-install is FORBIDDEN " +
			"(default; opt in with NORMA_RIPGREP_ALLOW_INSTALL=1) — using the pure-Go walk")
	default:
		log.Printf("[grep] ripgrep unavailable (not on PATH, and the opt-in npm install " +
			"did not produce a binary) — using the pure-Go walk")
	}
	return ""
}

// ripgrepInstallForbidden reports whether installing ripgrep is forbidden.
//
// F279: this returns TRUE BY DEFAULT. That inversion is the fix — the previous
// code asked "is installing forbidden?", so an unattended machine installed. The
// question is now "did a human allow it?", and the answer to a question nobody
// asked is no.
//
// NORMA_RIPGREP_NO_INSTALL wins over the opt-in: main.go sets it as a
// belt-and-suspenders layer, so a stale ALLOW_INSTALL left in a developer's
// shell profile must not resurrect the install on a host that forbade it.
func ripgrepInstallForbidden() bool {
	if os.Getenv("NORMA_RIPGREP_NO_INSTALL") != "" {
		return true
	}
	return !envTruthy(os.Getenv("NORMA_RIPGREP_ALLOW_INSTALL"))
}

// envTruthy parses an opt-in flag strictly. Only an explicit truthy value counts
// as consent: a lenient parser's failure mode is an unattended production
// install, so "", "0", "false", "no" and "off" all mean NO. Surrounding
// whitespace is tolerated because environment blocks on Windows are edited by
// hand.
func envTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// InstallPolicyForLog renders the current install policy for startup logging.
// Exported so cmd/artex can state the same fact in its own boot line: an operator
// reading the log must be able to tell "installing is forbidden" from "installing
// failed" without reading this source file.
func InstallPolicyForLog() string {
	if os.Getenv("NORMA_DISABLE_RIPGREP") != "" {
		return "ripgrep disabled (NORMA_DISABLE_RIPGREP)"
	}
	if ripgrepInstallForbidden() {
		return "auto-install forbidden (secure default)"
	}
	return "auto-install ALLOWED by NORMA_RIPGREP_ALLOW_INSTALL"
}

func resolveRipgrep() string {
	if p := robustLookPath("rg"); p != "" {
		return p
	}
	// F279: the default is "do not install". Reaching the network requires an
	// explicit opt-in; every other path degrades to the pure-Go walk.
	if ripgrepInstallForbidden() {
		return ""
	}
	return installRipgrepViaNpm()
}

// robustLookPath resolves name like exec.LookPath, but survives a malformed PATH
// (F272/R323). Two stdlib behaviours made ripgrep silently unreachable on this
// host:
//
//  1. On Windows LookPath delegates to filepath.SplitList. One segment carrying a
//     stray '"' (observed in the production registry:
//     `...\Windows Performance Toolkit"`) makes SplitList swallow everything up to
//     the NEXT quote, splicing the rest of PATH into a single unopenable
//     directory. Measured on the real production PATH: 120 ';'-separated segments
//     collapse to 50 entries, and `...\WinGet\Links\rg.exe` — which exists — is
//     never reached. (Whether the failure is best described as "LookPath aborts
//     the scan" or "LookPath is handed a corrupted search list" does not change
//     the outcome: rg is not found.)
//  2. LookPath does not append PATHEXT on Windows, so it never tries the ".exe"
//     that rg is actually installed as.
//
// This scanner therefore splits on the raw separator ITSELF, skips the malformed
// segment instead of letting it destroy its neighbours, and tries the Windows
// executable extensions explicitly. Skipping a bad segment is strictly safer than
// aborting: that directory is unopenable anyway, so nothing findable is lost.
//
// Deliberately NOT a general-purpose replacement — only the three names this file
// resolves (rg/npm) go through it, and exec.LookPath remains the fallback so a
// clean PATH behaves exactly as before.
func robustLookPath(name string) string {
	// exec.LookPath FIRST: on a well-formed PATH it is the correct, POSIX-faithful
	// answer (it honours PATHEXT-adjacent platform rules and error semantics), so
	// taking its result whenever it succeeds keeps the fix a pure fallback and
	// preserves every existing behaviour. Only when it fails do we retry by hand.
	if p, err := exec.LookPath(name); err == nil {
		return p
	}

	var exts []string
	if runtime.GOOS == "windows" {
		// rg also ships as a bare "rg" or ".cmd"/".bat" shim (npm puts npm.cmd on
		// PATH). ".exe" first because that is how @vscode/ripgrep installs it.
		exts = []string{".exe", ".cmd", ".bat", ".com", ""}
	} else {
		exts = []string{""}
	}

	for _, seg := range strings.Split(pathForScan(), string(os.PathListSeparator)) {
		// Skip, do not abort. NOTE: this deliberately does NOT call
		// filepath.SplitList — that is the corrupted function. SplitList strips
		// quotes and splices everything between a stray '"' and the next quote into
		// ONE segment, so it hands back a list with the remaining directories
		// destroyed; splitting on the raw separator is what preserves them, and is
		// the entire point of this fallback.
		//
		// An empty segment is skipped too: on Windows it means the CWD, which must
		// never be searched implicitly for a binary to execute.
		if seg == "" || strings.ContainsRune(seg, '"') {
			continue
		}
		dir := filepath.Clean(seg)
		for _, ext := range exts {
			full := filepath.Join(dir, name+ext)
			if st, err := os.Stat(full); err == nil && !st.IsDir() {
				return full
			}
		}
	}
	return ""
}

// pathForScan returns the raw PATH string. Kept as a function (rather than reading
// os.Getenv inline in robustLookPath) so tests can pin the exact environment the
// scanner must survive without mutating process state for other tests.
func pathForScan() string { return os.Getenv("PATH") }

func installRipgrepViaNpm() string {
	// F279: unreachable unless ripgrepInstallForbidden() returned false, i.e. a
	// human set NORMA_RIPGREP_ALLOW_INSTALL. Re-checked here anyway so this
	// function cannot reach the network if a future caller forgets the gate —
	// the network call belongs to the gate, not to this helper's good behaviour.
	if ripgrepInstallForbidden() {
		return ""
	}
	if _, err := exec.LookPath("npm"); err != nil {
		return "" // no npm → Go fallback
	}
	cmd := exec.Command("npm", "install", "-g", "@vscode/ripgrep")
	if err := cmd.Run(); err != nil {
		return ""
	}
	if p, err := exec.LookPath("rg"); err == nil {
		return p
	}
	return npmGlobalRipgrep()
}

// npmGlobalRipgrep locates the rg binary vendored by @vscode/ripgrep in the npm
// global root (it exposes no `rg` command, so we resolve the path directly).
func npmGlobalRipgrep() string {
	out, err := exec.Command("npm", "root", "-g").Output()
	if err != nil {
		return ""
	}
	name := "rg"
	if runtime.GOOS == "windows" {
		name = "rg.exe"
	}
	p := filepath.Join(strings.TrimSpace(string(out)), "@vscode", "ripgrep", "bin", name)
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}

// ripgrepReq carries the parsed Grep parameters for the ripgrep backend.
type ripgrepReq struct {
	pattern, glob, typ, mode         string
	ignoreCase, multiline, showLines bool
	before, after                    int
	root                             string
	headLimit                        *int
	offset                           int
	// maxDepth is the walk depth cap (0 = unlimited). rg gets --max-depth, so rg
	// stops descending at the same depth the Go walk does.
	maxDepth int
	// maxFiles is the file-count cap (0 = unlimited). rg has NO flag for this:
	// --max-count bounds matches PER FILE and --max-filesize bounds BYTES per
	// file, so neither bounds the number of files visited. The cap is therefore
	// enforced on rg's output by capRipgrepOutput below. F237.
	//
	// DIVISION OF LABOUR: maxDepth is a true walk guard (rg stops early), while
	// maxFiles is output truncation only — rg has already finished scanning when
	// the cap is applied, so it does not save rg any CPU. Depth and the caller's
	// context remain the guards that bound the work; maxFiles bounds what reaches
	// the model. This split is the point of the comment above the struct: the file
	// cap must bind on the DEFAULT backend too, not only when rg is missing.
	maxFiles int
}

// Sentinel separators used to recover the path from a line of rg output. rg
// takes a separate field separator for match lines and for context lines, which
// is exactly the distinction needed: content mode prints
// "path<sep><line><sep><content>", with ':' for a match line and '-' for a
// context line, so the two must stay distinguishable to restore the original
// bytes. An ASCII control character is safe here — it cannot appear in a legal
// path.
//
// --null was REJECTED for this job: it rewrites the separator after the path to a
// single NUL regardless of match/context, which destroys the ':' vs '-'
// distinction and makes the original bytes unrecoverable.
const (
	rgMatchSep   = "\x1f" // ASCII Unit Separator   — stands in for ':' on match lines
	rgContextSep = "\x1e" // ASCII Record Separator — stands in for '-' on context lines
)

// rgEnv returns a copy of the process environment with RIPGREP_CONFIG_PATH
// neutralised (F257/R309). ripgrep honours that variable automatically, so an
// inherited value would let a user config file inject flags (e.g. --line-number,
// --color=always) that reshape rg's output before this package's parser sees it.
//
// We blank the variable rather than only stripping it: setting it to the empty
// string is ripgrep's documented way to disable config loading, and it works even
// if a case-variant (Ripgrep_Config_Path) would otherwise be re-read on Windows.
// The blanked entry is appended last — on Windows a later duplicate KEY= wins —
// so no surviving entry can carry the real path.
func rgEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		if strings.HasPrefix(strings.ToUpper(kv), "RIPGREP_CONFIG_PATH=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "RIPGREP_CONFIG_PATH=")
}

// runWithRipgrep runs the query through the rg binary and formats the result.
// Returns ok=false when rg failed for a real reason (not "no matches"), so the
// caller falls back to the Go implementation.
//
// ctx is wired to the child process (F234): a cancelled round kills rg instead
// of leaving it to scan a 50k-file tree after the planner has already given up.
func runWithRipgrep(ctx context.Context, rg string, r ripgrepReq, tc *ToolContext) (Result, bool) {
	// Run inside root so printed paths are root-relative (matching the Go impl).
	// This is resolved BEFORE the args are built, because the file cap needs to
	// know whether the root is a single file: rg then prints no path at all, so a
	// one-file root can never exceed a cap of one or more and keeps the untouched
	// (and therefore byte-identical) uncapped path.
	dir, target := r.root, "."
	rootIsFile := false
	if st, err := os.Stat(r.root); err == nil && !st.IsDir() {
		dir, target = filepath.Dir(r.root), filepath.Base(r.root)
		rootIsFile = true
	}
	capped := r.maxFiles > 0 && !rootIsFile
	args := rgArgs(r, capped, target)

	cmd := exec.CommandContext(ctx, rg, args...)
	cmd.Dir = dir
	// Do not let an inherited RIPGREP_CONFIG_PATH reach the child, even though
	// --no-config is already on the argv. Belt and suspenders: a blank value
	// disables the config file (verified on Windows), and the dedup guarantees a
	// case-variant duplicate cannot reintroduce the real path.
	cmd.Env = rgEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		// Cancellation is checked FIRST, before the exit-code-1 branch. A killed rg
		// can exit 1, and 1 also means "no matches" — so testing the exit code first
		// would report a cancelled search as a clean "No matches found", which reads
		// as a definite answer when the truth is "we stopped early". The context is
		// the only trustworthy signal here.
		if ctxCancelled(ctx) {
			return Text("[Grep interrupted: the caller cancelled or timed out; results are incomplete]"), true
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return Text("No matches found"), true // rg exit 1 = no matches
		}
		// Not a cancellation and not "no matches": do NOT fall back to the Go walk
		// blindly for every failure — that would restart the scan whenever rg is
		// merely unhappy about its arguments. Real failures still fall back, which
		// is the pre-existing contract.
		return Result{}, false
	}
	if capped {
		return formatCappedRipgrep(string(out), r, tc), true
	}
	trimmed := strings.TrimRight(string(out), "\n")
	if trimmed == "" {
		return Text("No matches found"), true
	}
	lines := strings.Split(trimmed, "\n")
	headLimit := 250
	if r.headLimit != nil {
		headLimit = *r.headLimit
	}
	kept, more := applyHeadOffset(lines, headLimit, r.offset)
	res := strings.Join(kept, "\n")
	if len(kept) > 0 {
		res += "\n"
	}
	if more > 0 {
		res += fmt.Sprintf("... [%d more result(s) — page with offset=%d, or head_limit=0 for all] ...\n", more, r.offset+len(kept))
	}
	return Text(Capture(tc, res)), true
}

// formatCappedRipgrep enforces the file cap on rg's stdout, then pages and
// captures the kept lines.
//
// This is OUTPUT TRUNCATION, not an early exit. rg has already finished scanning
// by the time this runs, so it does NOT save rg any CPU: the depth cap
// (--max-depth) and the caller's context remain the guards that bound the work,
// and this one bounds what reaches the model. That is deliberate — streaming the
// child's stdout and killing it at the cap would save the scan, but a partially
// read stdout pipe that is then killed can block rg on write and hang the tool,
// which is a worse failure than a wasted scan.
//
// The notice wording is the one the Go walk emits for the same condition
// (walkGuard.notice), so a cap reads the same on both backends.
func formatCappedRipgrep(out string, r ripgrepReq, tc *ToolContext) Result {
	trimmed := strings.TrimRight(out, "\n")
	if trimmed == "" {
		return Text("No matches found")
	}
	seen := make(map[string]bool, r.maxFiles)
	kept := make([]string, 0, len(trimmed)/32)
	dropped := false
	for _, ln := range strings.Split(trimmed, "\n") {
		path, restored, track := rgLinePath(ln, r.mode, r.showLines)
		switch {
		case !track:
			// "--" (group break) and lines without a recoverable path cannot
			// introduce a new file, so they never consume the cap. They are kept
			// only while the cap has not bitten yet, so a truncated result set
			// does not end in a dangling separator.
			if dropped {
				continue
			}
			kept = append(kept, ln)
		case seen[path]:
			kept = append(kept, restored)
		case len(seen) < r.maxFiles:
			seen[path] = true
			kept = append(kept, restored)
		default:
			dropped = true
		}
	}
	// rg prints the "--" group break BEFORE the group that follows it, so a cap
	// that cuts the following group off leaves a separator dangling at the end.
	// Anything after it was dropped, so the separator no longer separates two
	// groups — drop it too. (Without this the output ends in a bare "--".)
	for len(kept) > 0 && kept[len(kept)-1] == "--" {
		kept = kept[:len(kept)-1]
	}
	notice := ""
	if dropped {
		notice = fmt.Sprintf(
			"[Grep reached its file cap of %d files; results are truncated. Set %s=0 for an unlimited walk]",
			r.maxFiles, envGlobMaxFiles)
	}

	headLimit := 250
	if r.headLimit != nil {
		headLimit = *r.headLimit
	}
	page, more := applyHeadOffset(kept, headLimit, r.offset)
	res := strings.Join(page, "\n")
	if len(page) > 0 {
		res += "\n"
	}
	if more > 0 {
		res += fmt.Sprintf("... [%d more result(s) — page with offset=%d, or head_limit=0 for all] ...\n", more, r.offset+len(page))
	}
	if notice != "" {
		res += notice + "\n"
	}
	return Text(Capture(tc, res))
}

// rgLinePath extracts the file path from one line of rg output and returns that
// line with the sentinels restored to the bytes rg would have printed without
// them. track is false for a line that cannot introduce a new file.
//
// The modes delimit the path differently, and only content mode honours the
// field separators (rg's -l and -c ignore them), so each is parsed as rg
// actually prints it with a cap active:
//   - files_with_matches: one bare path per line, no separator.
//   - count:              "path:count" — split at the LAST ':' so a drive letter
//     or other ':' in the path cannot be mistaken for the delimiter.
//   - content:            "path<sep><line><sep><content>" with line numbers, and
//     "path<sep><content>" without them; <sep> is \x1f on a match line and \x1e
//     on a context line, restored to ':' and '-' respectively.
//
// Byte transparency in content mode is real, but its scope must be stated
// precisely: only the separator bytes rg itself printed in the line HEADER are
// rewritten. Everything from the end of the header onwards is copied through
// byte for byte, so content that itself contains \x1f or \x1e comes back
// unchanged. This is NOT "content is never touched": the earlier wording claimed
// byte-identical output with no precondition, which held only while the content
// happened to contain neither sentinel. The header is located by position (it is
// the first thing on the line, right after the path), never by searching the
// content, which is what makes the guarantee hold for arbitrary content.
func rgLinePath(ln, mode string, lineNums bool) (path, restored string, track bool) {
	if ln == "--" {
		return "", ln, false
	}
	switch mode {
	case "files_with_matches":
		return ln, ln, true
	case "count":
		i := strings.LastIndex(ln, ":")
		if i < 0 {
			return "", ln, false
		}
		return ln[:i], ln, true
	default: // content
		// The real separator is whichever sentinel occurs FIRST. rg prints the
		// path before the line number and before the content, so the first
		// sentinel on the line is the one delimiting the path. Searching them in
		// a fixed order instead picks a \x1f sitting inside a context line's text
		// and splits the line in the wrong place: the path swallows the line
		// number, the seen[path] key gets poisoned, and the \x1e leaks through to
		// the model (F242).
		iMatch := strings.Index(ln, rgMatchSep)
		iCtx := strings.Index(ln, rgContextSep)
		var sep, orig string
		i := -1
		switch {
		case iMatch >= 0 && (iCtx < 0 || iMatch < iCtx):
			sep, orig, i = rgMatchSep, ":", iMatch
		case iCtx >= 0:
			sep, orig, i = rgContextSep, "-", iCtx
		default:
			return "", ln, false // no separator at all: nothing to recover
		}
		// The second separator must be the SAME sentinel: only that one appears a
		// second time in the header, so a \x1f inside the content of a \x1e line
		// must never be mistaken for a header byte.
		//
		// The header holds exactly one separator without line numbers
		// ("path<sep>content") and exactly two with them
		// ("path<sep><line><sep><content>"). Counting from the real layout, instead
		// of rewriting a hard-coded two, is what keeps the second half of F242
		// shut: with lineNums=false an unconditional Replace(..., 2) consumed a
		// genuine \x1f out of the content and handed the model ':' where the file
		// really held a byte. The lookahead still guards the second rewrite, so a
		// header shorter than expected can never run past the line.
		n := 1
		if lineNums && strings.Index(ln[i+len(sep):], sep) >= 0 {
			n = 2
		}
		path = ln[:i]
		restored = path + strings.Replace(ln[i:], sep, orig, n)
		return path, restored, true
	}
}

// rgArgs builds the ripgrep argv. It is separated from runWithRipgrep so the
// exact command line the tool issues can be asserted directly (F257/R309): the
// config-file defences are argv-level guarantees, not something a test should
// re-create by hand.
func rgArgs(r ripgrepReq, capped bool, target string) []string {
	// --no-config is the primary defence (F257/R309): ripgrep otherwise reads the
	// file named by RIPGREP_CONFIG_PATH and applies its flags to this invocation.
	// A user config carrying --line-number or --color=always would silently change
	// rg's output shape underneath the parser below. Placed first so it can never
	// be shadowed by an inherited flag; rg's own argv still wins over the config,
	// so an explicit -n below still takes effect.
	args := []string{"--color", "never", "--no-config"}
	if r.maxDepth > 0 {
		// --max-depth counts directory levels below the root, the same way the Go
		// guard counts path segments, so both backends stop at the same depth.
		args = append(args, "--max-depth", strconv.Itoa(r.maxDepth))
	}
	if r.ignoreCase {
		args = append(args, "-i")
	}
	if r.multiline {
		args = append(args, "-U", "--multiline-dotall")
	}
	switch r.mode {
	case "files_with_matches":
		args = append(args, "-l")
	case "count":
		args = append(args, "-c")
	default: // content
		args = append(args, "--no-heading")
		if r.showLines {
			args = append(args, "-n")
		} else {
			// F257/R309: be EXPLICIT. Without this we rely on rg's default, but
			// RIPGREP_CONFIG_PATH can inject -n from a user config file, and then
			// the header has two separators while rgLinePath expects one for
			// lineNums=false (F242) — leaking a raw \x1f into text the model reads.
			// --no-config above should already prevent that; this keeps the argv
			// self-describing even if a future edit drops --no-config.
			args = append(args, "--no-line-number")
		}
		if r.before > 0 {
			args = append(args, "-B", strconv.Itoa(r.before))
		}
		if r.after > 0 {
			args = append(args, "-A", strconv.Itoa(r.after))
		}
		// Only when a file cap is active. The sentinels exist so that the cap can
		// tell file boundaries apart from content; with maxFiles==0 the original
		// argv is used verbatim, so the default path stays byte-identical (F237).
		if capped {
			args = append(args,
				"--field-match-separator", rgMatchSep,
				"--field-context-separator", rgContextSep)
		}
	}
	if r.glob != "" {
		args = append(args, "--glob", r.glob)
	}
	if r.typ != "" {
		if _, known := rgFileTypes[strings.ToLower(r.typ)]; known {
			args = append(args, "--type", r.typ)
		} else {
			args = append(args, "--glob", "*."+r.typ) // unknown type → extension glob
		}
	}
	// `-e pattern --` keeps a pattern/path starting with '-' from being read as a flag.
	args = append(args, "-e", r.pattern, "--", target)
	return args
}
