package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var skipDirs = map[string]bool{".git": true, "node_modules": true, "vendor": true}

// NewGlob builds the Glob tool: find files by pattern, newest first.
func NewGlob() CoreTool {
	return Build(Spec{
		Name:        "Glob",
		Description: "Finds files whose path matches a glob pattern (supports ** for any depth, e.g. \"**/*.go\"). Returns paths sorted by modification time, newest first.",
		Prompt:      "Use this instead of `find`. The pattern matches paths relative to the search directory.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Glob pattern, e.g. src/**/*.go"},
				"path":    map[string]any{"type": "string", "description": "Directory to search (default working dir)."},
			},
			"required": []any{"pattern"},
		},
		ReadOnly:    always,
		Concurrent:  always,
		Permissions: allowReadOnly,
		Run:         runGlob,
	})
}

// Glob walk guards (F233). The walk below is bounded by THREE guards, and the
// division of labour matters — do not describe the ctx one as the fix.
//
//  1. PRIMARY guard — the depth cap (default 20) and the file cap (default
//     10000). This is what actually bounds the walk: it is enforced on every
//     entry, needs no cooperation from the caller, and holds even when the run
//     carries no deadline at all. A planner round that issued one Glob against a
//     task directory with deep nesting / 50k+ files blocked for 25+ minutes
//     because neither cap existed; the caps are the root fix that ends the hang.
//  2. SECONDARY guard — the context check (pre-walk probe, the in-walk
//     <-ctx.Done() returning filepath.SkipAll, and the post-walk settle). It is
//     FORWARD defence: it can only fire when the caller passes a context that
//     can be cancelled. On the planner path that is usually NOT the case, so it
//     does not carry the fix (why: see below).
//  3. The dropped context (`_ context.Context`) was a genuine defect and is
//     worth fixing on its own terms, but in the hang that F233 diagnosed it was
//     not what kept the round blocked.
//
// Why ② cannot fire on the planner path: the harness gives a tool a deadline
// only when the run has a wall-clock budget. harness/query.go:465 sets
// l.toolCtx = l.ctx unconditionally, and :466 wraps it in context.WithDeadline
// only under `if l.in.MaxDuration > 0`. The planner passes ownBudget = 0 to
// clampMaxDuration (agent/planner.go:483); with no task deadline that returns
// (0, false), so MaxDuration is 0 and toolCtx has no deadline. A planner Glob
// with no task deadline is therefore unbounded by ctx and is stopped only by ①.
// When the task DOES have a deadline, MaxDuration is the remaining wall-clock
// time and the ctx guard does take effect — that is the forward-defence half,
// and it is real; it is just not what saved the observed round.
//
// HISTORY: F233's original causal story was "the ctx was dropped, so the round
// hung". R257 read both paths above and corrected it: the ctx guard could not
// have fired in the measured scenario, the depth/file caps are the actual
// protection. The caps and the ctx plumbing were all worth adding; only the
// causality was overstated. Keep the code as is — do not "restore" the ctx-only
// reading, and do not remove the ctx checks on the grounds that they rarely fire.
//
// Both limits are env-tunable and 0 means "no limit", so an operator can get the
// old behaviour back without a rebuild. Note that 0 also disables the only guard
// that holds when the caller supplies no deadline, so do not recommend it casually.
const (
	defaultGlobMaxDepth = 20
	defaultGlobMaxFiles = 10000

	envGlobMaxDepth = "ARTEX_GLOB_MAX_DEPTH"
	envGlobMaxFiles = "ARTEX_GLOB_MAX_FILES"
)

// globLimit reads one limit env var. Unset or unparsable keeps the default;
// 0 (or negative) disables the limit, which is the documented fallback.
func globLimit(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if n <= 0 {
		return 0
	}
	return n
}

func runGlob(ctx context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	var in struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	root := tc.WorkingDir
	if in.Path != "" {
		root = resolvePath(tc, in.Path)
	}
	if root == "" {
		root = "."
	}
	maxDepth := globLimit(envGlobMaxDepth, defaultGlobMaxDepth)
	maxFiles := globLimit(envGlobMaxFiles, defaultGlobMaxFiles)

	type match struct {
		path string
		mod  int64
	}
	var matches []match
	var (
		filesSeen   int
		walkErrs    int
		depthHit    bool
		capHit      bool
		interrupted bool
	)
	// An already-cancelled caller gets no walk at all.
	if ctx != nil && ctx.Err() != nil {
		interrupted = true
	}
	if !interrupted {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			// Cancellation is checked first: the caller may be gone while this
			// entry is unreadable, and SkipAll is what actually ends the walk.
			if ctx != nil {
				select {
				case <-ctx.Done():
					interrupted = true
					return filepath.SkipAll
				default:
				}
			}
			if err != nil {
				// Not swallowed silently any more: counted, and reported below.
				// Permission denied / path too long must not read as "no match".
				walkErrs++
				return nil
			}
			rel, rerr := filepath.Rel(root, p)
			if rerr != nil {
				rel = p
			}
			if rel != "." && maxDepth > 0 && globDepth(rel) > maxDepth {
				depthHit = true
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if skipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			filesSeen++
			if maxFiles > 0 && filesSeen > maxFiles {
				capHit = true
				return filepath.SkipAll
			}
			if matchGlob(in.Pattern, rel) {
				var mod int64
				if info, e := d.Info(); e == nil {
					mod = info.ModTime().UnixNano()
				}
				matches = append(matches, match{p, mod})
			}
			return nil
		})
		// A walk stopped by SkipAll reports nil; trust the context, not the error.
		if ctx != nil && ctx.Err() != nil {
			interrupted = true
		}
	}

	sort.Slice(matches, func(i, j int) bool { return matches[i].mod > matches[j].mod })

	var notices []string
	if interrupted {
		notices = append(notices, fmt.Sprintf("[Glob interrupted: the caller cancelled or timed out after %d files; results are incomplete]", filesSeen))
	}
	if depthHit {
		notices = append(notices, fmt.Sprintf("[Glob reached its depth limit of %d levels; deeper directories were not scanned. Set %s=0 for an unlimited walk]", maxDepth, envGlobMaxDepth))
	}
	if capHit {
		notices = append(notices, fmt.Sprintf("[Glob reached its file cap of %d entries; results are truncated. Set %s=0 for an unlimited walk]", maxFiles, envGlobMaxFiles))
	}
	if walkErrs > 0 {
		notices = append(notices, fmt.Sprintf("[Glob skipped %d entries it could not read (permission denied or path too long)]", walkErrs))
	}
	notice := strings.Join(notices, "\n")

	if len(matches) == 0 {
		if notice == "" {
			return Text("No files found"), nil
		}
		return Text("No files found\n" + notice), nil
	}
	var b strings.Builder
	for _, m := range matches {
		b.WriteString(m.path)
		b.WriteByte('\n')
	}
	if notice != "" {
		b.WriteString(notice)
		b.WriteByte('\n')
	}
	return Text(Capture(tc, b.String())), nil
}

// globDepth is the number of path segments below the search root.
func globDepth(rel string) int {
	if rel == "" || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

func matchGlob(pattern, path string) bool {
	pattern = filepath.ToSlash(pattern)
	path = filepath.ToSlash(path)
	if !strings.Contains(pattern, "/") {
		if ok, _ := filepath.Match(pattern, filepath.Base(path)); ok {
			return true
		}
	}
	return globSegments(strings.Split(pattern, "/"), strings.Split(path, "/"))
}

func globSegments(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(name); i++ {
			if globSegments(pat[1:], name[i:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	if ok, _ := filepath.Match(pat[0], name[0]); !ok {
		return false
	}
	return globSegments(pat[1:], name[1:])
}

// NewGrep builds the Grep tool: regex content search (RE2).
const grepDescription = "A powerful search tool built on ripgrep\n" +
	"\n" +
	"Usage:\n" +
	"- ALWAYS use Grep for search tasks. NEVER invoke `grep` or `rg` as a Bash command. The Grep tool has been optimized for correct permissions and access.\n" +
	"- Supports full regex syntax (e.g., \"log.*Error\", \"function\\s+\\w+\")\n" +
	"- Filter files with glob parameter (e.g., \"*.js\", \"**/*.tsx\") or type parameter (e.g., \"js\", \"py\", \"rust\")\n" +
	"- Output modes: \"content\" shows matching lines, \"files_with_matches\" shows only file paths (default), \"count\" shows match counts\n" +
	"- Use Agent tool for open-ended searches requiring multiple rounds\n" +
	"- Pattern syntax: Uses ripgrep (not grep) - literal braces need escaping (use `interface\\{\\}` to find `interface{}` in Go code)\n" +
	"- Prefer `head_limit` to avoid large result sets.\n" +
	"- Multiline matching: By default patterns match within single lines only. For cross-line patterns like `struct \\{[\\s\\S]*?field`, use `multiline: true`\n" +
	"- Prefer Grep over terminal rg/grep for codebase search unless you specifically need shell features."

func NewGrep() CoreTool {
	return Build(Spec{
		Name:        "Grep",
		Description: grepDescription,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string", "description": "RE2 regular expression to search for."},
				"path":        map[string]any{"type": "string", "description": "File or directory to search. Defaults to the working directory."},
				"glob":        map[string]any{"type": "string", "description": "Only search files matching this glob, e.g. *.go or *.{ts,tsx}"},
				"type":        map[string]any{"type": "string", "description": "Only search a file type, e.g. go, py, js, ts, rust, java. Unknown types are treated as an extension (type:foo → *.foo)."},
				"output_mode": map[string]any{"type": "string", "description": "files_with_matches (default) | content | count"},
				"-i":          map[string]any{"type": "boolean", "description": "Case-insensitive."},
				"-n":          map[string]any{"type": "boolean", "description": "Show line numbers (content mode). Default true."},
				"-A":          map[string]any{"type": "integer", "description": "Lines of context to show after each match (content mode)."},
				"-B":          map[string]any{"type": "integer", "description": "Lines of context to show before each match (content mode)."},
				"-C":          map[string]any{"type": "integer", "description": "Lines of context before and after each match (content mode)."},
				"multiline":   map[string]any{"type": "boolean", "description": "Multiline mode: . matches newlines and patterns may span lines. Default false."},
				"head_limit":  map[string]any{"type": "integer", "description": "Limit output to the first N results (lines/files/counts). Default 250; pass 0 for unlimited."},
				"offset":      map[string]any{"type": "integer", "description": "Skip the first N results before applying head_limit (paging). Default 0."},
			},
			"required": []any{"pattern"},
		},
		ReadOnly:    always,
		Concurrent:  always,
		Permissions: allowReadOnly,
		Run:         runGrep,
	})
}

func runGrep(ctx context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	var in struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		Type       string `json:"type"`
		OutputMode string `json:"output_mode"`
		IgnoreCase bool   `json:"-i"`
		LineNums   *bool  `json:"-n"`
		After      int    `json:"-A"`
		Before     int    `json:"-B"`
		Context    int    `json:"-C"`
		Multiline  bool   `json:"multiline"`
		HeadLimit  *int   `json:"head_limit"`
		Offset     int    `json:"offset"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	before, after := in.Before, in.After
	if in.Context > 0 {
		before, after = in.Context, in.Context
	}
	// RE2 inline flags: (?i) case-insensitive, (?s) dotall for multiline.
	flags := ""
	if in.IgnoreCase {
		flags += "i"
	}
	if in.Multiline {
		flags += "s"
	}
	pat := in.Pattern
	if flags != "" {
		pat = "(?" + flags + ")" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return Errorf(fmt.Sprintf("Error: invalid regex: %v", err)), nil
	}
	root := tc.WorkingDir
	if in.Path != "" {
		root = resolvePath(tc, in.Path)
	}
	if root == "" {
		root = "."
	}
	mode := in.OutputMode
	if mode == "" {
		mode = "files_with_matches"
	}
	showLines := true
	if in.LineNums != nil {
		showLines = *in.LineNums
	}

	// Prefer the ripgrep binary when available; fall back to the Go walk below.
	// Guards (F234, extended by F237): both backends are bounded by the SAME two
	// caps. rg runs under the caller's context and gets --max-depth, and its
	// output is file-capped by the same ARTEX_GLOB_MAX_FILES limit the Go walk
	// counts with — before F237 that cap bound only the Go walk, so the fast
	// (default) backend was the unbounded one, which is the wrong way round.
	// maxFiles == 0 keeps rg's argv untouched, so "no limit" is byte-identical.
	depthCap := globLimit(envGlobMaxDepth, defaultGlobMaxDepth)
	fileCap := globLimit(envGlobMaxFiles, defaultGlobMaxFiles)
	if rg := RipgrepPath(); rg != "" {
		if res, ok := runWithRipgrep(ctx, rg, ripgrepReq{
			pattern: in.Pattern, glob: in.Glob, typ: in.Type, mode: mode,
			ignoreCase: in.IgnoreCase, multiline: in.Multiline, showLines: showLines,
			before: before, after: after, root: root, headLimit: in.HeadLimit, offset: in.Offset,
			maxDepth: depthCap, maxFiles: fileCap,
		}, tc); ok {
			return res, nil
		}
	}

	typeGlobs := rgTypeGlobs(in.Type)
	var results []grepHit
	scan := func(p, base string) {
		fh := scanFile(p, base, re, mode, showLines, in.Multiline, before, after)
		if fh != nil {
			results = append(results, *fh)
		}
	}
	info, statErr := os.Stat(root)
	if statErr != nil {
		return Errorf(fmt.Sprintf("Error: %v", statErr)), nil
	}
	guard := newWalkGuard("Grep", "files", envGlobMaxDepth, envGlobMaxFiles, defaultGlobMaxDepth, defaultGlobMaxFiles)
	// Path ①: a directory root — the bounded walk.
	// Path ②: a single-file root — one stat'd file, no walk to bound, but the
	// caller may still be gone, so the cancellation check applies before the read.
	if info.IsDir() {
		guard.alreadyCancelled(ctx)
		if !guard.cancelled {
			_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				// Cancellation first: the caller may be gone while this entry is
				// unreadable, and SkipAll is what actually ends the walk.
				if guard.stop(ctx) {
					return filepath.SkipAll
				}
				if err != nil {
					// Not swallowed silently any more: counted, and reported below.
					// Permission denied / path too long must not read as "no match".
					guard.walkErrs++
					return nil
				}
				rel, rerr := filepath.Rel(root, p)
				if rerr != nil {
					rel = p
				}
				if guard.tooDeep(rel) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if d.IsDir() {
					if skipDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				base := filepath.Base(p)
				if in.Glob != "" {
					if ok, _ := filepath.Match(in.Glob, base); !ok {
						return nil
					}
				}
				if len(typeGlobs) > 0 && !matchAnyGlob(typeGlobs, base) {
					return nil
				}
				// Counted after the filters: the cap must bound real search work,
				// not the number of files that happened to be in the tree.
				if guard.take() {
					return filepath.SkipAll
				}
				scan(p, root)
				return nil
			})
			guard.settle(ctx)
		}
	} else {
		if !ctxCancelled(ctx) {
			guard.take()
			scan(root, filepath.Dir(root))
			guard.settle(ctx)
		} else {
			guard.cancelled = true
		}
	}
	notice := guard.notice()
	if len(results) == 0 {
		if notice == "" {
			return Text("No matches found"), nil
		}
		return Text("No matches found\n" + notice), nil
	}
	sort.Slice(results, func(i, j int) bool { return results[i].path < results[j].path })

	// Flatten to output entries per mode, then page with offset + head_limit.
	var lines []string
	switch mode {
	case "content":
		for _, r := range results {
			lines = append(lines, r.lines...)
		}
	case "count":
		for _, r := range results {
			lines = append(lines, fmt.Sprintf("%s: %d", r.path, r.count))
		}
	default: // files_with_matches
		for _, r := range results {
			lines = append(lines, r.path)
		}
	}
	headLimit := 250
	if in.HeadLimit != nil {
		headLimit = *in.HeadLimit
	}
	kept, more := applyHeadOffset(lines, headLimit, in.Offset)
	out := strings.Join(kept, "\n")
	if len(kept) > 0 {
		out += "\n"
	}
	if more > 0 {
		out += fmt.Sprintf("... [%d more result(s) — page with offset=%d, or head_limit=0 for all] ...\n", more, in.Offset+len(kept))
	}
	// Appended after the paging note: an incomplete result set must say so even
	// when head_limit already truncated it, and the guard text never claims a
	// count it cannot see.
	if notice != "" {
		out += notice + "\n"
	}
	return Text(Capture(tc, out)), nil
}

// rgFileTypes maps a ripgrep-style file type to its globs (common subset).
var rgFileTypes = map[string][]string{
	"go":       {"*.go"},
	"py":       {"*.py", "*.pyi"},
	"python":   {"*.py", "*.pyi"},
	"js":       {"*.js", "*.jsx", "*.mjs", "*.cjs", "*.vue"},
	"ts":       {"*.ts", "*.tsx", "*.mts", "*.cts"},
	"rust":     {"*.rs"},
	"java":     {"*.java"},
	"kotlin":   {"*.kt", "*.kts"},
	"c":        {"*.c", "*.h"},
	"cpp":      {"*.cpp", "*.cc", "*.cxx", "*.hpp", "*.hh", "*.hxx", "*.h"},
	"cs":       {"*.cs"},
	"rb":       {"*.rb"},
	"ruby":     {"*.rb"},
	"php":      {"*.php"},
	"swift":    {"*.swift"},
	"sh":       {"*.sh", "*.bash", "*.zsh"},
	"html":     {"*.html", "*.htm"},
	"css":      {"*.css", "*.scss", "*.sass", "*.less"},
	"json":     {"*.json"},
	"yaml":     {"*.yaml", "*.yml"},
	"toml":     {"*.toml"},
	"xml":      {"*.xml"},
	"md":       {"*.md", "*.markdown"},
	"markdown": {"*.md", "*.markdown"},
	"sql":      {"*.sql"},
	"proto":    {"*.proto"},
}

// rgTypeGlobs resolves a type name to its globs; an unknown type falls back to
// treating it as a bare extension (type:foo → *.foo). Empty type → nil.
func rgTypeGlobs(t string) []string {
	if t == "" {
		return nil
	}
	if g, ok := rgFileTypes[strings.ToLower(t)]; ok {
		return g
	}
	return []string{"*." + t}
}

func matchAnyGlob(globs []string, name string) bool {
	for _, g := range globs {
		if ok, _ := filepath.Match(g, name); ok {
			return true
		}
	}
	return false
}

// applyHeadOffset skips the first offset entries then keeps at most limit (0 =
// unlimited). more is the number of entries beyond the kept window.
func applyHeadOffset(lines []string, limit, offset int) (kept []string, more int) {
	if offset > 0 {
		if offset >= len(lines) {
			return nil, 0
		}
		lines = lines[offset:]
	}
	if limit > 0 && len(lines) > limit {
		return lines[:limit], len(lines) - limit
	}
	return lines, 0
}

// grepHit holds one file's grep results.
type grepHit struct {
	path  string
	lines []string
	count int
}

func scanFile(path, base string, re *regexp.Regexp, mode string, showLines, multiline bool, before, after int) *grepHit {
	data, err := os.ReadFile(path)
	if err != nil || isBinary(data) {
		return nil
	}
	rel := path
	if r, e := filepath.Rel(base, path); e == nil {
		rel = r
	}
	lines := strings.Split(string(data), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1] // drop the empty element from a trailing newline
	}

	var matches []int
	if multiline {
		// Match against the whole file; a line "matches" if it overlaps any match span.
		lineStart := make([]int, len(lines))
		off := 0
		for i, ln := range lines {
			lineStart[i] = off
			off += len(ln) + 1 // + newline
		}
		hit := make([]bool, len(lines))
		for _, loc := range re.FindAllIndex(data, -1) {
			s, e := loc[0], loc[1]
			for i := range lines {
				ls, le := lineStart[i], lineStart[i]+len(lines[i])
				if s <= le && e > ls {
					hit[i] = true
				}
			}
		}
		for i, h := range hit {
			if h {
				matches = append(matches, i)
			}
		}
	} else {
		for i, ln := range lines {
			if re.MatchString(ln) {
				matches = append(matches, i)
			}
		}
	}
	if len(matches) == 0 {
		return nil
	}
	res := &grepHit{path: rel, count: len(matches)}
	if mode != "content" {
		return res
	}

	isMatch := make(map[int]bool, len(matches))
	for _, m := range matches {
		isMatch[m] = true
	}
	// Collect the set of line indices to print (matches plus context), in order.
	var order []int
	seen := map[int]bool{}
	for _, m := range matches {
		lo, hi := m-before, m+after
		if lo < 0 {
			lo = 0
		}
		if hi >= len(lines) {
			hi = len(lines) - 1
		}
		for j := lo; j <= hi; j++ {
			if !seen[j] {
				seen[j] = true
				order = append(order, j)
			}
		}
	}
	sort.Ints(order)

	hasContext := before > 0 || after > 0
	prev := -2
	for _, j := range order {
		if hasContext && prev >= 0 && j != prev+1 {
			res.lines = append(res.lines, "--") // separate non-contiguous groups
		}
		sep := "-" // context line
		if isMatch[j] {
			sep = ":" // matching line
		}
		if showLines {
			res.lines = append(res.lines, fmt.Sprintf("%s%s%d%s%s", rel, sep, j+1, sep, lines[j]))
		} else {
			res.lines = append(res.lines, fmt.Sprintf("%s%s%s", rel, sep, lines[j]))
		}
		prev = j
	}
	return res
}
