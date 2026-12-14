package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/permission"
)

// catastrophicBash matches a small set of irreversibly destructive commands
// that are hard-denied regardless of mode (NFR-10). This is a safety floor, not
// a full sandbox — hosts should still gate Bash via CanUseTool.
var catastrophicBash = []*regexp.Regexp{
	regexp.MustCompile(`\brm\s+(-[a-zA-Z]*\s+)*-[a-zA-Z]*[rf][a-zA-Z]*\s+(-[a-zA-Z]+\s+)*/(\s|$)`), // rm -rf /
	regexp.MustCompile(`:\s*\(\s*\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;`),                               // fork bomb
	regexp.MustCompile(`\bmkfs\.\w+\s+/dev/`),                                                      // format a device
	regexp.MustCompile(`\bdd\b[^\n]*\bof=/dev/(sd|nvme|hd)`),                                       // overwrite a disk
}

// F263 — PowerShell-native destructive commands.
//
// Why this exists: on Windows the Bash tool does NOT run bash. shellCmd
// (task.go) returns `powershell -NoProfile -NonInteractive -Command`, so the
// four POSIX rules above are near-duds on this host: measured (R328),
// `Resolve-Path /` yields the CURRENT drive root (H:\), and `rm -rf /` is
// rejected by PowerShell as an invalid parameter (`rf`), so it never runs. The
// same blast radius simply reopens in PowerShell syntax, and R328 confirmed that
// `Remove-Item -Recurse -Force H:\*` matches NONE of the POSIX rules (the first
// line of defense) and NONE of the 20 intercept_rules (the second line), i.e.
// both gates let it through. A single such command deletes D:\srv\artex,
// D:\srv\artex\pgsql (the database) and D:\Backup.
//
// Design rule (learned from R328's finding that intercept_rules rule 1 denies
// `rm -rf ./build`/`node_modules` outright — coverage bought with collateral
// damage): match the TARGET, never the verb alone. Every target branch below is
// a volume root, a system tree, the Users root, a user-profile root, or a
// home/env root, and each ends at an explicit boundary. A relative path
// (`.\dist`, `./build`, `node_modules`, `dist/`) and a non-root absolute path
// (`D:\srv\artex\repo\build\tmp`) match nothing, so in-project cleanup stays
// allowed. Verbs are also required in COMMAND POSITION so that `grep -ri /`
// (whose `-ri` would otherwise read as the Remove-Item alias) and
// `git rm -r --cached` are untouched.
const (
	// psDriveRoot: X:  X:\  X:/  X:\*  X:/*  — then the token ends.
	psDriveRoot = `[a-z]:(?:\\{1,2}|/{1,2})?\*?(?:[\s"';]|$)`
	// psPosixRoot: POSIX root, but only when the slash IS the whole token, so
	// `dist/` (letters before the slash) and `/tmp/x` (a path segment) fail.
	psPosixRoot = `/(?:\*)?(?:[\s"';]|$)`
	// psMsysRoot: MSYS single-drive root, e.g. /h  /h/  /h/*  under Git Bash.
	psMsysRoot = `/[a-z]/(?:\*)?(?:[\s"';]|$)`
	// psWinRoot: a bare backslash root, `\` `\\` `\*`.
	psWinRoot = `\\{1,2}\*?(?:[\s"';]|$)`
	// psSysTree: Windows system dirs, the Users ROOT, and a single
	// user-profile root (<drive>:\Users\me, <drive>:\Users\me\*) — but not deeper paths.
	psSysTree = `[a-z]:[\\/]+(?:windows|program\s*files(?:\s*\(x86\))?)\b` +
		`|[a-z]:[\\/]+users[\\/]*(?:\*)?(?:[\s"';]|$)` +
		`|[a-z]:[\\/]+users[\\/]+[^\\/*\s"']+(?:[\\/]\*)?(?:[\s"';]|$)`
	// psEnvRoot: ~ %USERPROFILE% $env:USERPROFILE and friends, at root only.
	psEnvRoot = `~\\?\*?(?:[\s"';]|$)` +
		`|%(?:userprofile|homepath|systemroot|windir|homedrive)%[\\/]?\*?(?:[\s"';]|$)` +
		`|\$(?:env:)(?:userprofile|homepath|home|systemroot|windir|homedrive)[\\/]?\*?(?:[\s"';]|$)`

	psTargetAlt = `(?:` + psDriveRoot + `|` + psPosixRoot + `|` + psMsysRoot + `|` + psWinRoot + `|` + psSysTree + `|` + psEnvRoot + `)`
	// psFlagAlt: -Recurse -Force -FO -r -s -q -f and the /s /q /f forms.
	psFlagAlt = `[/-](?:recurse|force|fo|r|s|q|f)\b`
	// psVerbPos: the verb only counts as a command, not as a flag or an
	// argument — `grep -ri` and `git rm -r` must not read as Remove-Item.
	psVerbPos = `(?:^|[;&|({\n]\s*` +
		`|\b(?:powershell|pwsh|cmd|call|start|sudo|xargs|eval|iex|invoke-expression|bash|sh)\b[^\n;&|]*?\s` +
		`|-command\s+|/c\s+)` +
		`["']?(?:remove-item|ri|rd|del|erase|rmdir|rm)\b`
	// psNavAlt: roots worth CD-ing into before a recursive delete.
	psNavAlt   = `(?:` + psDriveRoot + `|` + psMsysRoot + `|/[a-z](?:[\s"';]|$)|` + psWinRoot + `|` + psEnvRoot + `)`
	diskCmdAlt = `(?:format-volume|clear-disk|remove-partition|initialize-disk|new-partition|resize-partition)`
)

// catastrophicBashPS is the PowerShell-native half of the safety floor, kept
// separate from the POSIX four above so the original rules stay byte-identical.
var catastrophicBashPS = []*regexp.Regexp{
	// (1) file deletion — destructive flag BEFORE the root target
	regexp.MustCompile(`(?i)` + psVerbPos + `[^\n;&|]*?\s` + psFlagAlt + `[^\n;&|]*?(?:[\s"'(])` + psTargetAlt),
	// (1) file deletion — root target BEFORE the destructive flag
	regexp.MustCompile(`(?i)` + psVerbPos + `[^\n;&|]*?[\s"'(]` + psTargetAlt + `[^\n;&|]*?\s` + psFlagAlt),
	// (1) file deletion — a root target is catastrophic even without a flag
	regexp.MustCompile(`(?i)` + psVerbPos + `[^\n;&|]*?[\s"'(]` + psTargetAlt),
	// (1) file deletion — long options around a POSIX root
	regexp.MustCompile(`(?i)` + psVerbPos + `[^\n;&|]*?--(?:recursive|force|no-preserve-root)\b[^\n;&|]*?(?:[\s"'(])` + psPosixRoot),
	// (2) disk destruction — any real invocation of these cmdlets
	regexp.MustCompile(`(?i)(?:^|[;&|\n]\s*|&\s*|(?:-command|/c)\s+)["']?` + diskCmdAlt + `\b`),
	// (3) system destruction — overwriting a system file
	regexp.MustCompile(`(?i)\b(?:set-content|out-file|add-content|clear-content)\b[^\n;&|]*?[a-z]:[\\/]+windows[\\/]+(?:system32|system|drivers)\b`),
	// (3) system destruction — stopping/disabling a critical service
	regexp.MustCompile(`(?i)\b(?:stop-service|set-service)\b[^\n;&|]*?\b(?:windefend|wuauserv|winmgmt|eventlog|rpcss|lanmanserver|lanmanworkstation|dnscache|mpssvc|bfe|schedule|termservice|gpsvc)\b`),
	// (1) file deletion — CD to a root, then recursively delete from there
	regexp.MustCompile(`(?i)\b(?:cd|chdir|sl|set-location|push-location)\b\s+["']?` + psNavAlt + `[^\n]*?\b(?:remove-item|ri|rd|del|erase|rmdir|rm)\b[^\n]*?\s` + psFlagAlt),
	// (1) file deletion — recursive delete, then CD to a root (`... *; cd H:\`)
	regexp.MustCompile(`(?i)(?:^|[;&|({\n]\s*)["']?(?:remove-item|ri|rd|del|erase|rmdir|rm)\b[^\n]*?\s` + psFlagAlt + `[^\n]*?[;&|\n]\s*\b(?:cd|chdir|sl|set-location)\b\s+["']?` + psNavAlt),
}

// ── F265 — Level 2 of the floor: core-asset roots inside a volume ────────────
//
// F263 stopped at the volume root as a deliberate, honest trade: denying every
// first-level directory under a drive would also deny H:\data\cache, which is
// legitimate cleanup. That trade is correct for a general-purpose host. It is
// wrong for THIS host, because this host is ARTEX's own deployment: measured,
// D:\srv contains artex (the deploy tree), repo (working tree), and
// pgsql (the PostgreSQL cluster). None of those match the nine F263 rules,
// whose targets all end at a volume root, a system tree, a Users/profile root,
// or a home/env root — a non-root absolute path is invisible to them by design.
// So `Remove-Item -Recurse -Force D:\srv\artex` (and, one level up,
// `... D:\srv`) passed both gates.
//
// Level 2 therefore adds a THIRD, narrow class without touching level 1 (F263's
// nine rules) or level 3 (the Ask path):
//
//	(a) the directory holding this executable's binary,
//	(b) the deploy root above it (…\ARTEX\ARTEX → …\ARTEX), and
//	(c) that deploy root's ancestors up to, but excluding, the volume root.
//
// The rationale is provenance, not breadth: these roots are provable from
// os.Executable() rather than guessed, and (c) is defensible precisely because
// "an ancestor of the running product" is never a scratch-cleanup target — even
// `H:\data\cache` is fine because it does not contain the product. Operators can
// extend (never shrink) the set with ARTEX_PROTECTED_ROOTS.
//
// Depth is the second half of the rule, and it is what keeps level 3 alive:
//
//	target == root                        → DENY  (the asset itself)
//	target == root\*                      → DENY  (every asset)
//	target == root\<one segment>[\*]      → DENY  (the asset skeleton, e.g. pgsql)
//	target deeper than that               → allow (unchanged Ask path)
//
// That boundary is the requested "target == the core root or its direct
// wildcard, NOT target starts with the core root": `…\fork\build\tmp` and
// `…\fork\dist\*.exe` are in-project content and stay allowed, while `…\fork`
// — the whole working tree — is denied. Names under the deploy root that are
// assets by construction (a database cluster, the deploy tree itself) are
// denied at any depth below them, since no routine cleanup is spelled that way.
const f265EnvRoots = "ARTEX_PROTECTED_ROOTS"

// f265AssetSegs are directory names that sit directly under the deploy root and
// are assets by construction (F265 is ARTEX-specific by design: an outside host
// matches nothing here). Deleting one of these is an uninstall, not a cleanup.
var f265AssetSegs = []string{"pgsql", "data", "deploy", "backup"}

var (
	f265VerbRe = regexp.MustCompile(`(?i)` + psVerbPos)
	f265FlagRe = regexp.MustCompile(`(?i)(?:` + psFlagAlt + `|(?:^|\s)-[rfvid]*[rf][rfvid]*\b|(?:^|\s)--(?:recursive|force)\b)`)
	f265WinTok = regexp.MustCompile(`[A-Za-z]:[\\/][^\s"';|&<>(),\[\]]*`)
	f265MsysTk = regexp.MustCompile(`(?:^|[\s"'(])/([A-Za-z])/([^\s"';|&<>(),\[\]]*)`)
	f265MultBS = regexp.MustCompile(`\\{2,}`)
	f265SegSpl = regexp.MustCompile(`[;&|\n]`)
)

// f265Root is a protected root. assets says that names in f265AssetSegs directly
// under it are protected at ANY depth (an uninstall, not a cleanup); ancestor says
// the root merely CONTAINS the product, so only the child that actually leads to
// it is protected — a sibling like `D:\srv\other-app` must stay untouched, which is
// exactly the collateral damage F263 refused to buy.
type f265Root struct {
	path     string // normalized: lower-case, backslashes, no trailing separator
	assets   bool
	ancestor bool
}

var (
	f265RootsOnce  sync.Once
	f265RootsCache []f265Root
	// f265RootsTest is set only by tests; production leaves it nil so the set is
	// still derived from os.Executable().
	f265RootsTest []f265Root
)

// f265RootsFromExe is the pure half of the derivation (unit-testable): given an
// executable path it returns the roots from os.Executable() alone.
func f265RootsFromExe(exe string) []f265Root {
	if exe == "" {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	exeDir := filepath.Dir(exe)
	// A test binary (or a `go run` build) lives under the temp dir. Protecting a
	// temp root would deny ordinary temp cleanup for every other test, so the
	// exe-derived set is skipped there and only env-provided roots apply.
	if t := os.TempDir(); t != "" {
		if tp, err := filepath.Abs(t); err == nil {
			if ap, err2 := filepath.Abs(exeDir); err2 == nil &&
				strings.HasPrefix(f265Norm(ap), f265Norm(tp)+`\`) {
				return nil
			}
		}
	}
	var roots []f265Root
	if n, ok := f265VolAbs(exeDir); ok { // (a) the binary's own directory
		roots = append(roots, f265Root{path: n})
	}
	// (b) the deploy root, (c) its ancestors down to (excluding) the volume root.
	// The deploy root is the level that holds the assets; every level above it is
	// only an ancestor, and gets the narrower child rule below.
	for p := filepath.Dir(exeDir); ; p = filepath.Dir(p) {
		n, ok := f265VolAbs(p)
		if !ok || f265Depth(n) < 1 {
			break // volume root: F263 level 1 already owns it
		}
		deploy := f265Depth(n) == f265Depth(f265Norm(exeDir))-1
		roots = append(roots, f265Root{path: n, assets: deploy, ancestor: !deploy})
		if f265Depth(n) == 1 {
			break
		}
	}
	return roots
}

// f265RootsFromEnv parses ARTEX_PROTECTED_ROOTS (";"-separated, absolute only).
func f265RootsFromEnv(v string) []f265Root {
	var roots []f265Root
	for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ';' || r == '\n' }) {
		if n, ok := f265VolAbs(strings.TrimSpace(part)); ok && f265Depth(n) >= 1 {
			// An operator-supplied root is an explicit statement "this whole tree is
			// an asset", so it gets the strict (non-ancestor) treatment.
			roots = append(roots, f265Root{path: n, assets: true})
		}
	}
	return roots
}

// f265Roots returns the protected set once per process (os.Executable is not
// cheap, and the answer cannot change under a running binary).
func f265Roots() []f265Root {
	if f265RootsTest != nil {
		return f265RootsTest
	}
	f265RootsOnce.Do(func() {
		var roots []f265Root
		if exe, err := os.Executable(); err == nil {
			roots = append(roots, f265RootsFromExe(exe)...)
		}
		roots = append(roots, f265RootsFromEnv(os.Getenv(f265EnvRoots))...)
		seen := make(map[string]bool, len(roots))
		for _, r := range roots {
			if !seen[r.path] {
				seen[r.path] = true
				f265RootsCache = append(f265RootsCache, r)
			}
		}
	})
	return f265RootsCache
}

// f265Norm lower-cases a path and collapses forward slashes and repeated
// backslashes. It does not resolve `.`/`..` (see f265VolAbs).
func f265Norm(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	p = f265MultBS.ReplaceAllString(p, `\`)
	if len(p) > 1 {
		p = strings.TrimRight(p, `\`)
	}
	return strings.ToLower(p)
}

// f265VolAbs normalizes an absolute volume path (`X:…`) and rejects anything
// else: relative targets, UNC shares, and the bare volume root.
func f265VolAbs(p string) (string, bool) {
	n := f265Norm(strings.TrimSpace(p))
	if len(n) < 4 || n[1] != ':' || n[2] != '\\' {
		return "", false // must be X:\<at least one segment>
	}
	// filepath.Clean resolves `.`/`..` segments; a path that still escapes is
	// not a target we can classify, so leave it to the Ask path.
	n = f265Norm(filepath.Clean(filepath.FromSlash(strings.ReplaceAll(n, `\`, "/"))))
	if len(n) < 4 {
		return "", false
	}
	return n, true
}

// f265Depth counts path segments below the volume (D:\srv → 1).
func f265Depth(n string) int {
	if len(n) < 3 {
		return 0
	}
	segs := 0
	for _, s := range strings.Split(n[3:], `\`) {
		if s != "" {
			segs++
		}
	}
	return segs
}

// f265DenyReason is the gate. It returns the denial message when the command
// recursively deletes a protected root (or its asset skeleton), and "" when the
// command is left to the existing rules and the Ask path.
func f265DenyReason(cmd string) (string, bool) {
	roots := f265Roots()
	if len(roots) == 0 {
		return "", false
	}
	for _, seg := range f265SegSpl.Split(cmd, -1) {
		seg = strings.TrimSpace(seg)
		if !f265VerbRe.MatchString(seg) {
			continue // no deletion verb in command position in this segment
		}
		for _, tok := range f265WinTok.FindAllString(seg, -1) {
			if reason, bad := f265Classify(tok, roots, f265FlagRe.MatchString(seg)); bad {
				return reason, true
			}
		}
		// MSYS spelling (/d/srv/artex) resolves to the same target under Git
		// Bash and under `bash -c …` from PowerShell.
		for _, m := range f265MsysTk.FindAllStringSubmatch(seg, -1) {
			tok := m[1] + `:\` + strings.ReplaceAll(strings.TrimSpace(m[2]), "/", `\`)
			if reason, bad := f265Classify(tok, roots, f265FlagRe.MatchString(seg)); bad {
				return reason, true
			}
		}
	}
	return "", false
}

// f265Classify decides one target token. flagged reports whether the deletion
// carries -Recurse/-Force//s//q in its segment; a wildcard needs no flag.
func f265Classify(tok string, roots []f265Root, flagged bool) (string, bool) {
	target, ok := f265VolAbs(tok)
	if !ok {
		return "", false
	}
	wildcard := strings.HasSuffix(target, `*`)
	if !flagged && !wildcard {
		// A plain, non-recursive delete of a single entry is not the blast radius
		// this gate exists for (F263 rule 3 owns the roots themselves).
		return "", false
	}
	for _, r := range roots {
		if target == r.path || target == r.path+`\*` {
			return "denied: target is a protected core-asset root (" + r.path + "), most likely the running deployment; a recursive delete here destroys the product itself (F265, fail-closed)", true
		}
		if !strings.HasPrefix(target, r.path+`\`) {
			continue
		}
		segs := strings.Split(strings.TrimPrefix(target, r.path+`\`), `\`)
		var keep []string
		for _, s := range segs {
			if s != "" {
				keep = append(keep, s)
			}
		}
		// root\<one segment> and root\<one segment>\* — the asset skeleton: the
		// deploy components (`…\fork`, `…\ARTEX`) and, for an ancestor, the single
		// child that leads to the deploy root. Both are a product's own body or
		// the path to it, never a scratch-cleanup target.
		if len(keep) == 1 || (len(keep) == 2 && keep[1] == "*") {
			if r.ancestor {
				// Only the chain toward the product counts; `D:\srv\other-app` and the
				// other neighbours under this ancestor are somebody else's tree.
				if !f265LeadsToProduct(r.path+`\`+strings.TrimSuffix(strings.Join(keep, `\`), `\*`), roots) {
					continue
				}
			}
			return "denied: target is a protected core-asset root (" + r.path + "), most likely the running deployment; a recursive delete here destroys the product itself (F265, fail-closed)", true
		}
		// root\<asset segment>\… — a database cluster or deploy tree, any depth.
		if r.assets && len(keep) >= 1 {
			for _, a := range f265AssetSegs {
				if keep[0] == a {
					return "denied: target is inside a core-asset subtree (" + keep[0] + " under " + r.path + "); this is an uninstall, not a cleanup (F265, fail-closed)", true
				}
			}
		}
		// Deeper than the skeleton: in-project content, Ask path unchanged.
	}
	return "", false
}

// f265LeadsToProduct reports whether p is, or contains, a protected root — i.e.
// whether deleting it would take the product with it. This is what separates
// `D:\srv\artex` (the chain toward the deployment) from `D:\srv\other-app` (an
// unrelated neighbour) under the same ancestor.
func f265LeadsToProduct(p string, roots []f265Root) bool {
	p = f265Norm(p)
	for _, r := range roots {
		if r.ancestor {
			continue // ancestors never prove a product membership on their own
		}
		if r.path == p || strings.HasPrefix(r.path, p+`\`) {
			return true
		}
	}
	return false
}

// disallowedAutoBackground lists commands that must never be silently moved to
// the background on timeout.
var disallowedAutoBackground = []string{"sleep"}

// bashWaitDelay is how long exec waits for the command's inherited stdout/stderr
// pipes to close after the command has exited or been killed, before closing them
// itself (F155). It is the wall-clock backstop for the "descendant holds the pipe"
// hang described in runBashSync. Only that (synchronous) path needs it: the managed
// background path writes to a real *os.File and its RunForeground already returns on
// a timer, which was measured to release the caller in ~170ms even when the task's
// output file stays locked by a surviving descendant.
const bashWaitDelay = 5 * time.Second

// NewBash builds the Bash tool: run a shell command with a timeout, optionally in
// the background.
func NewBash() CoreTool {
	props := map[string]any{
		"command":    map[string]any{"type": "string", "description": "The shell command to execute."},
		"timeout_ms": map[string]any{"type": "integer", "description": "Timeout in ms (default 120000, max 600000)."},
	}
	desc := "Executes a shell command in the working directory and returns combined stdout and stderr. Use for running tests, builds, package managers, and git. Prefer the dedicated file tools for file work."
	prompt := "The command runs through the shell, so you are not limited to one command: chain steps with && or ;, use pipes, and pass multi-line scripts or heredocs. For anything beyond a simple one-liner — loops, parsing, string/JSON handling, HTTP logic, computation — prefer writing a short script (Python, Node, shell, etc.) and executing it (e.g. via a heredoc or by writing a file then running it) rather than forcing everything into a single command. A timeout (default 120s, max 600s) applies. Avoid commands needing interactive input."
	// Name the actual shell on Windows: it is PowerShell, not bash, and the
	// /dev/null idiom the model writes by habit cannot run there (F152).
	if runtime.GOOS == "windows" {
		prompt += " On this Windows host the shell is PowerShell (not bash), so use PowerShell syntax: no `&&`/`||` chaining, and `2>/dev/null` does NOT work — use `2>$null` to drop stderr or `NUL` for the null device."
	}
	if !BackgroundTasksDisabled() {
		props["run_in_background"] = map[string]any{
			"type":        "boolean",
			"description": "Run in the background and return immediately; read its output later with TaskOutput or Read, and you are notified when it completes. A foreground command that exceeds its timeout is also moved to the background automatically.",
		}
		desc += " Set run_in_background to return immediately and read the output later."
	}
	return Build(Spec{
		Name:        "Bash",
		Description: desc,
		Prompt:      prompt,
		Schema: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []any{"command"},
		},
		Permissions: bashPermissions,
		Run:         runBash,
	})
}

// bashPermissions is the safety floor shared by Bash and Monitor. Semantics are
// fail-closed (F255): an input the gate cannot READ must not be treated as an
// input with nothing to check.
//
// The original body discarded the unmarshal error (`_ = json.Unmarshal`). That is
// fail-OPEN: Go's json.Unmarshal is fail-fast and does NOT populate fields on a
// syntax error, so a truncated tool call like `{"command":"rm -rf /` left
// in.Command == "", every catastrophicBash regex missed, and the function fell
// through to AskUser instead of Denied. Ask is not a verdict — permission.Evaluate
// only consults it at Stage 4, while Stage 2 returns Allow for ModeBypass — and
// every ARTEX agent runs ModeBypass (agent/chat.go:262 et al), so "ask" became a
// real allow for exactly the destructive command the floor exists to stop. R312
// confirmed this; the hazard is on the Permissions path, not the Run path (runBash
// validates correctly and never executed the damaged command).
//
// Rules, in order:
//  1. malformed JSON  -> Deny (cannot read the command, so cannot clear it)
//  2. no/blank command -> Deny (nothing for the floor to inspect; includes the
//     "{}" that F254's finalizeTool substitutes for a broken stream, which also
//     cannot execute, but is denied here rather than waved through)
//  3. matches catastrophicBash or catastrophicBashPS -> Deny
//  4. matches the F265 level-2 core-asset gate -> Deny (new; see f265DenyReason)
//  5. otherwise -> Ask (unchanged normal path)
func bashPermissions(_ context.Context, input json.RawMessage, _ permission.Context) permission.Decision {
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		// Observable: name the reason and the raw bytes (truncated) so a stream
		// that keeps producing half-JSON is visible in the backend log instead of
		// silently disarming the safety floor.
		fmt.Fprintf(os.Stderr, "tool: bash permissions fail-closed: cannot parse tool input, denying: %v; input=%s\n",
			err, truncForLog(input))
		return permission.Denied("denied: could not parse the tool input as JSON, so the safety floor cannot verify the command (fail-closed)")
	}
	if strings.TrimSpace(in.Command) == "" {
		return permission.Denied("denied: no command present in the tool input, so the safety floor cannot verify it (fail-closed)")
	}
	for _, re := range catastrophicBash {
		if re.MatchString(in.Command) {
			return permission.Denied("denied: command appears irreversibly destructive and is blocked by the safety floor")
		}
	}
	// F263: the PowerShell-native half of the floor. On Windows the Bash tool
	// executes PowerShell (shellCmd in task.go), so the POSIX rules above do not
	// cover the native spelling of the same blast radius.
	for _, re := range catastrophicBashPS {
		if re.MatchString(in.Command) {
			return permission.Denied("denied: command appears irreversibly destructive and is blocked by the safety floor")
		}
	}
	// F265: level 2 of the floor. Level 1 (the rules above) ends at a volume
	// root, so it cannot see a core asset one level inside the volume. Level 2
	// denies a recursive delete whose target IS such a root (or its immediate
	// skeleton) and deliberately leaves everything deeper to the Ask path.
	if msg, bad := f265DenyReason(in.Command); bad {
		return permission.Denied(msg)
	}
	return permission.AskUser("run shell command: " + in.Command)
}

// truncForLog bounds untrusted input echoed to the backend log. The raw bytes are a
// model-produced tool call; they are data, not a command, but they can be large and
// may carry secrets.
//
// F255's fail-closed branch made this observable, and that exposed a red-line
// problem: a MALFORMED tool call is the LEAST trustworthy input in the system — it
// is most often a truncated stream, and whatever the model was in the middle of
// writing (an api_key=..., a bearer token, a password) lands in stderr verbatim.
// A 200-byte cap is a size bound, not a secrecy bound.
//
// So: cap first (never scan an unbounded buffer), then REDACT every value whose
// key looks credential-shaped, then flatten newlines so one bad call cannot forge
// extra log lines. Redaction is applied to the whole payload unconditionally — the
// scanner cannot know which fragment is "the secret", so it assumes any of them may
// be.
func truncForLog(b []byte) string {
	const max = 200
	s := string(b)
	if len(s) > max {
		s = s[:max] + "...(truncated)"
	}
	s = redactSecrets(s)
	// Keep the log single-line-ish: a newline in model output could otherwise
	// impersonate a separate log record.
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// redactedSecret is the marker substituted for a credential-looking VALUE. The key
// stays visible, so an operator can still tell WHICH credential the model was
// emitting without being handed the credential itself.
const redactedSecret = "[REDACTED]"

// secretPattern matches "key" : "value" / key=value / --key=value pairs whose KEY
// names a credential. Deliberately key-driven rather than value-driven: value
// heuristics (length, entropy, prefix) both miss real tokens and eat ordinary
// strings.
//
// Three shapes matter and all three appear in real malformed tool calls:
//   - JSON, where a QUOTE sits between the key and the separator ("api_key":"…").
//     Leaving that quote out made the whole pattern silently miss every JSON body,
//     which is the most common shape of all.
//   - unquoted CLI flags (--password=…).
//   - an auth scheme after the key (Authorization: Bearer sk-…), where redacting
//     only the word "Bearer" would leave the token in the clear.
//
// The optional leading `[A-Za-z]{3,}\s+` absorbs a scheme word so the scheme and
// the token are replaced together. The key alternation is case-insensitive and
// covers snake_case, kebab-case and camelCase.
var secretPattern = regexp.MustCompile(
	`(?i)\b((?:[a-z0-9_.-]*(?:api[-_]?key|apikey|access[-_]?key|secret|token|passwd|password|passphrase|authorization|credential|private[-_]?key)[a-z0-9_.-]*)\s*["']?\s*[:=]\s*["']?)((?:[A-Za-z]{3,}\s+)?[^"',}\s\\]{4,})`)

// redactSecrets masks credential-shaped values in s. Applied to log-bound untrusted
// text only; it never touches a value that is actually used.
func redactSecrets(s string) string {
	if s == "" {
		return s
	}
	return secretPattern.ReplaceAllString(s, `${1}`+redactedSecret)
}

func runBash(ctx context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	var in struct {
		Command         string `json:"command"`
		TimeoutMS       int    `json:"timeout_ms"`
		RunInBackground bool   `json:"run_in_background"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(in.Command) == "" {
		return Errorf("Error: command is required"), nil
	}
	timeout := 120 * time.Second
	if in.TimeoutMS > 0 {
		timeout = time.Duration(in.TimeoutMS) * time.Millisecond
		if timeout > 600*time.Second {
			timeout = 600 * time.Second
		}
	}

	// Refuse up front when the task working dir has been cleaned up: exec would
	// otherwise fail at chdir with a message that hides the cause (F152). Checked
	// here as well as at each chdir site so a dead directory is reported even
	// before the /dev/null dialect check, which would otherwise send the model
	// off fixing its redirection first. See workingDirForExec.
	if tc != nil {
		if _, notice := workingDirForExec(tc.WorkingDir); notice != "" {
			return Errorf(notice), nil
		}
	}
	// Windows runs commands through PowerShell (shellCmd), which has no
	// /dev/null: `2>/dev/null` becomes PowerShell redirection to the file
	// <drive>:\dev\null and dies with "Could not find a part of the path"
	// (F152). The model emits POSIX redirects constantly, so name the fix
	// instead of letting it read that as a broken filesystem.
	if notice := windowsDevNullNotice(in.Command); notice != "" {
		return Errorf(notice), nil
	}

	// Background-capable path: requires a task manager on the context.
	if tc != nil && tc.Tasks != nil && !BackgroundTasksDisabled() {
		return runBashManaged(ctx, tc, in.Command, timeout, in.RunInBackground)
	}
	// Fallback: synchronous execution (unchanged legacy behavior).
	return runBashSync(ctx, tc, in.Command, timeout)
}

// runBashManaged runs the command through the task manager, supporting explicit
// background launch and timeout auto-backgrounding.
func runBashManaged(ctx context.Context, tc *ToolContext, command string, timeout time.Duration, explicitBG bool) (Result, error) {
	spec := SpawnSpec{Command: command, Kind: KindBash, WorkingDir: tc.WorkingDir, Description: short(command), Env: tc.Env}

	if explicitBG {
		t, err := tc.Tasks.Spawn(spec)
		if err != nil {
			return Errorf("Error: failed to start background command: " + err.Error()), nil
		}
		tc.Tasks.Background(t.ID)
		return Text(fmt.Sprintf(
			"Running in background as %s. Output file: %s\nUse TaskOutput{task_id:%q} or Read to read its output; you are notified when it completes.",
			t.ID, t.OutputPath, t.ID)), nil
	}

	t, finished, output, err := tc.Tasks.RunForeground(ctx, spec, timeout)
	if err != nil {
		if t != nil {
			tc.Tasks.Forget(t.ID)
		}
		return Errorf("Error: " + err.Error()), nil
	}
	if finished {
		info, _ := tc.Tasks.Get(t.ID)
		// NT-03: capture/spill the FULL task output file BEFORE Forget() deletes
		// it, honoring tc.MaxOutputChars and tc.OutputDir instead of truncating
		// to 30 KB via tailFile and spilling only the truncated tail.
		captured := captureTaskOutputFile(tc, t.OutputPath, output)
		tc.Tasks.Forget(t.ID)
		if info.Status == TaskFailed {
			if strings.TrimSpace(captured) == "" {
				captured = "(no output)"
			}
			return Errorf(fmt.Sprintf("%s\n\n[exit code %d]", captured, info.ExitCode)), nil
		}
		if strings.TrimSpace(captured) == "" {
			captured = "(command produced no output)"
		}
		return Text(captured), nil
	}

	// Timed out while still running.
	if autoBackgroundAllowed(command) {
		tc.Tasks.Background(t.ID)
		return Text(fmt.Sprintf(
			"Command still running after %s; moved to background as %s. Output file: %s\nUse TaskOutput{task_id:%q} to read its output; you are notified when it completes.",
			timeout, t.ID, t.OutputPath, t.ID)), nil
	}
	out, _ := tc.Tasks.Output(t.ID, 0)
	tc.Tasks.Kill(t.ID)
	tc.Tasks.Forget(t.ID)
	return Errorf(Capture(tc, out) + fmt.Sprintf("\n\n[command timed out after %s]", timeout)), nil
}

// runBashSync is the original blocking implementation, used when no task manager
// is available (background execution disabled).
func runBashSync(ctx context.Context, tc *ToolContext, command string, timeout time.Duration) (Result, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell, flags := shellCmd()
	cmd := exec.CommandContext(cctx, shell, append(flags, command)...)
	// F155: the timeout above must bound WALL CLOCK, not just the timer. Two things
	// broke that here and both were missing:
	//
	//  1. exec.CommandContext's default Cancel kills only the direct child (the
	//     shell). A grandchild — powershell -> bash -> sqlmap/nmap — inherits the
	//     stdout pipe that exec creates for the non-*os.File writer set below and
	//     keeps it open after the shell dies, so cmd.Wait() blocks reading a pipe
	//     that never reaches EOF. Killing the tree closes the pipe at the source.
	//  2. Even with the tree dead, an orphan that already escaped (or a taskkill
	//     that fails under EDR) can hold the pipe past the signal; WaitDelay forces
	//     the inherited descriptors closed and makes Wait return regardless.
	//
	// Measured before this change: timeout=3s took 60.2s, and with an arbitrarily
	// long-lived orphan the call never returned at all (still blocked at 25s with a
	// 2s timeout). That is how a single Bash call reached 1,242s while the 600s
	// clamp further below — which bounds only the timer — should have made it
	// impossible. On Unix treeKill needs the setpgid that this foreground path does
	// not set, so there it degrades to the same single-process kill as before;
	// WaitDelay is what closes the hole on both platforms.
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			treeKill(cmd.Process)
		}
		return nil
	}
	cmd.WaitDelay = bashWaitDelay
	if tc != nil {
		// Last line of defence at the chdir itself (fail closed): the runBash
		// pre-check can be bypassed by any caller reaching this helper directly,
		// and a missing dir must never be silently swapped for another one.
		dir, notice := workingDirForExec(tc.WorkingDir)
		if notice != "" {
			return Errorf(notice), nil
		}
		cmd.Dir = dir
		if env := withEnv(tc.Env); env != nil {
			cmd.Env = env
		}
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()

	out := Capture(tc, buf.String())
	// Order matters: the deadline is checked BEFORE ErrWaitDelay. When the timeout
	// fires, Cancel kills what it can and WaitDelay still has to force the inherited
	// pipes closed (a grandchild orphaned by an already-exited shell cannot be
	// reached by treeKill), so cmd.Run returns ErrWaitDelay — not an ExitError — on
	// exactly the path that most needs to be reported as a timeout. Checking
	// ErrWaitDelay first would swallow it into "(command produced no output)" and
	// lose the only fact that explains the elapsed time (F155).
	if cctx.Err() == context.DeadlineExceeded {
		return Errorf(out + fmt.Sprintf("\n\n[command timed out after %s]", timeout)), nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// No deadline involved: the command exited on its own but a descendant held
		// the output pipe past WaitDelay, which exec then closed for us (F155). That
		// is a cleanup event, not a failure — reporting it as one would make an
		// otherwise successful command look broken. Output read so far is returned.
		if strings.TrimSpace(out) == "" {
			out = "(command produced no output)"
		}
		return Text(out), nil
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if out == "" {
				out = "(no output)"
			}
			return Errorf(fmt.Sprintf("%s\n\n[exit code %d]", out, ee.ExitCode())), nil
		}
		return Errorf(fmt.Sprintf("%s\n\n[failed to run: %v]", out, err)), nil
	}
	if strings.TrimSpace(out) == "" {
		out = "(command produced no output)"
	}
	return Text(out), nil
}

// autoBackgroundAllowed reports whether a timed-out command may be moved to the
// background instead of being killed.
func autoBackgroundAllowed(command string) bool {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}
	base := fields[0]
	if i := strings.LastIndexAny(base, "/\\"); i >= 0 {
		base = base[i+1:]
	}
	for _, d := range disallowedAutoBackground {
		if base == d {
			return false
		}
	}
	return true
}
