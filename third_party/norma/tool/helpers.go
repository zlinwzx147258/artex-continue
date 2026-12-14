package tool

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const defaultMaxOutput = 30000

func maxOut(tc *ToolContext) int {
	if tc != nil && tc.MaxOutputChars > 0 {
		return tc.MaxOutputChars
	}
	return defaultMaxOutput
}

var spillSeq atomic.Int64

// Capture bounds a tool's textual output for the model. When the output exceeds
// the limit (ToolContext.MaxOutputChars, default 30000) and the host configured
// an OutputDir, the FULL output is written to a file there and a tight head + a
// pointer to that file is returned — so the model can read slices on demand
// (grep/sed) instead of losing the overflow. Without an OutputDir it falls back
// to a head+tail truncation (the overflow is discarded). Tools that produce
// potentially large output should return Capture(tc, output) rather than the raw
// string.
func Capture(tc *ToolContext, s string) string {
	max := maxOut(tc)
	if len(s) <= max {
		return s
	}
	if tc != nil && tc.OutputDir != "" {
		if path, err := spillOutput(tc.OutputDir, s); err == nil {
			ref := spillRef(tc, path)
			lines := strings.Count(s, "\n") + 1
			head := s[:runeFloor(s, max)]
			return head + fmt.Sprintf(
				"\n\n... <persisted-output>[Output too large: full %d bytes / %d lines.Full output saved to  %s </persisted-output>",
				len(s), lines, ref)
		}
	}
	return truncate(s, max)
}

func spillRef(tc *ToolContext, path string) string {
	ref := path
	if tc != nil && tc.WorkingDir != "" {
		// "outside the working dir" is exactly ".." or a path that LEAVES
		// it ("../x") — not anything merely starting with "..". A sibling
		// named "..cache" produced a pointer like "..cache/output-…" that
		// reads as an escape one level up (R75).
		if rel, e := filepath.Rel(tc.WorkingDir, path); e == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			ref = rel
		}
	}
	return ref
}

// captureTaskOutputFile bounds a completed foreground task's output file before
// Forget() deletes it (NT-03). When OutputDir is configured and the file exceeds
// maxOut(tc), the FULL file is streamed into OutputDir (preserving all bytes and
// reporting true byte/line counts) with a UTF-8-safe head preview. Without
// OutputDir, it reads bounded head+tail directly from disk without referencing
// the soon-deleted temp file.
func captureTaskOutputFile(tc *ToolContext, path, fallback string) string {
	if path == "" {
		return Capture(tc, fallback)
	}
	max := maxOut(tc)
	fi, err := os.Stat(path)
	if err != nil {
		return Capture(tc, fallback)
	}
	size := fi.Size()
	if size <= int64(max) {
		b, err := os.ReadFile(path)
		if err != nil {
			return Capture(tc, fallback)
		}
		return string(b)
	}
	if tc != nil && tc.OutputDir != "" {
		if spillPath, head, totalBytes, lines, err := spillOutputFile(tc.OutputDir, path, max); err == nil {
			ref := spillRef(tc, spillPath)
			return head + fmt.Sprintf(
				"\n\n... <persisted-output>[Output too large: full %d bytes / %d lines.Full output saved to  %s </persisted-output>",
				totalBytes, lines, ref)
		}
	}
	if s, err := truncateFile(path, size, max); err == nil {
		return s
	}
	return Capture(tc, fallback)
}

func spillOutputFile(dir, srcPath string, maxHead int) (dstPath, head string, totalBytes int64, lines int, err error) {
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return "", "", 0, 0, err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return "", "", 0, 0, err
	}
	defer src.Close()

	name := fmt.Sprintf("output-%d-%d.txt", time.Now().Unix(), spillSeq.Add(1))
	dstPath = filepath.Join(dir, name)
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", "", 0, 0, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(dstPath)
		}
	}()

	headBuf := make([]byte, 0, maxHead)
	buf := make([]byte, 32*1024)
	newlines := 0
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, werr := dst.Write(chunk); werr != nil {
				_ = dst.Close()
				return "", "", 0, 0, werr
			}
			totalBytes += int64(n)
			newlines += bytes.Count(chunk, []byte{'\n'})
			if len(headBuf) < maxHead {
				need := maxHead - len(headBuf)
				if need > n {
					need = n
				}
				headBuf = append(headBuf, chunk[:need]...)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = dst.Close()
			return "", "", 0, 0, rerr
		}
	}
	if err = dst.Close(); err != nil {
		return "", "", 0, 0, err
	}
	cleanup = false
	head = trimTrailingIncompleteUTF8(string(headBuf))
	return dstPath, head, totalBytes, newlines + 1, nil
}

func truncateFile(srcPath string, size int64, max int) (string, error) {
	if max <= 0 {
		max = defaultMaxOutput
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	half := max / 2
	headBytes, err := io.ReadAll(io.LimitReader(f, int64(half)))
	if err != nil {
		return "", err
	}
	head := trimTrailingIncompleteUTF8(string(headBytes))

	var tail string
	if half > 0 {
		off := size - int64(half)
		if off < 0 {
			off = 0
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return "", err
		}
		tailBytes, err := io.ReadAll(io.LimitReader(f, int64(half)))
		if err != nil {
			return "", err
		}
		tail = string(tailBytes)
		if off > 0 {
			if skip := runeCeil(tail, 0); skip > 0 {
				tail = tail[skip:]
			}
		}
		tail = trimTrailingIncompleteUTF8(tail)
	}
	omitted := size - int64(max)
	if omitted < 0 {
		omitted = 0
	}
	return head + fmt.Sprintf("\n\n... [%d characters truncated] ...\n\n", omitted) + tail, nil
}

// alreadyCaptured reports whether s already carries the SPILL marker Capture
// leaves behind. It is how the global post-tool net recognises output a tool
// already ran through Capture itself.
//
// Only the spill pointer counts. The head+tail truncation notice used to count
// too, but "…[N characters truncated]…" is what the generic truncate() writes for
// ANY budget — webfetch/websearch call truncate(s, 50000) directly — so treating
// it as "Capture already handled this" made CaptureOnce a no-op for them and
// silently disabled the session cap (default 30000, possibly far lower). Because a
// truncation notice reports the size of what was dropped, a second, tighter
// truncation still reports the true total (R75).
func alreadyCaptured(s string) bool {
	return strings.Contains(s, "<persisted-output>")
}

// CaptureOnce is Capture with an idempotency guard: output a tool already ran
// through Capture (so it carries a spill pointer or truncation notice) is
// returned unchanged. This lets a single post-tool net cap every tool's output
// without re-truncating or re-spilling what built-in / MCP / custom tools
// already handled themselves. Output within the limit is a no-op either way,
// since Capture returns it unchanged.
func CaptureOnce(tc *ToolContext, s string) string {
	if alreadyCaptured(s) {
		return s
	}
	return Capture(tc, s)
}

func spillOutput(dir, s string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := fmt.Sprintf("output-%d-%d.txt", time.Now().Unix(), spillSeq.Add(1))
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// hasDevNullRedirect reports whether command redirects INTO /dev/null, i.e. a
// `>` operator (in any of its `>`, `>>`, `2>`, `&>` forms) whose target is
// /dev/null.
//
// Quoting is tracked, so the literal uses of the same characters stay runnable:
// `echo "/dev/null"` and `grep -n '/dev/null' notes.txt` are legitimate commands
// that never touch the device, and a redirect-only test reports them correctly
// as non-redirects. Single quotes are literal in both shells; inside double
// quotes a backtick escapes the next character (PowerShell) and a backslash does
// (POSIX sh), so both are honoured when deciding whether a quote closes. The
// scan is pure string logic — no build tag — so the same cases are testable on
// every platform, with only the platform wrapper (windowsDevNullNotice) being
// Windows-specific.
//
// Not a redirect: leading digits such as the `2` in `x2>/dev/null` ARE the fd
// prefix, so they are ignored rather than treated as a word boundary; and a
// longer name such as /dev/nullx is a different path, not the null device.
func hasDevNullRedirect(command string) bool {
	const devNull = "/dev/null"
	inSingle, inDouble := false, false
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case inSingle:
			if c == '\'' {
				if i+1 < len(command) && command[i+1] == '\'' { // '' = escaped apostrophe
					i++
					continue
				}
				inSingle = false
			}
		case inDouble:
			switch c {
			case '`', '\\': // escape: skip the next byte, do not let it close the string
				i++
			case '"':
				inDouble = false
			}
		default:
			switch c {
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			case '>':
				j := i + 1
				if j < len(command) && command[j] == '>' { // >>
					j++
				}
				for j < len(command) && (command[j] == ' ' || command[j] == '\t') {
					j++
				}
				// The target may be quoted — `cmd 2>"/dev/null"`, `cmd
				// 2>'/dev/null'. Both shells accept all three spellings, and
				// quoting a path is ordinary defensive style, so a quoted
				// operand names the same device (R103). Without this the
				// detector missed those forms, windowsDevNullNotice stayed
				// silent, and the command reached PowerShell to fail with
				// "Could not find a part of the path" — the very symptom F152
				// exists to replace. Only a quote that the operand itself OPENS
				// is stripped; a quote already open at this point is a string
				// body (`echo "x >/dev/null"`), and the enclosing branch above
				// never reaches here for one anyway.
				target := command[j:]
				if len(target) > 0 && (target[0] == '"' || target[0] == '\'') {
					target = target[1:]
				}
				if !strings.HasPrefix(target, devNull) {
					continue
				}
				if k := len(command) - len(target) + len(devNull); k == len(command) || !isWordByte(command[k]) {
					return true
				}
			}
		}
	}
	return false
}

// isWordByte reports whether b would continue a path/word rather than terminate
// it, which is how `/dev/nullx` is told apart from `/dev/null` + a separator.
func isWordByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	}
	return b == '_' || b == '-' || b == '.'
}

// resolvePath joins a relative path against the working directory.
func resolvePath(tc *ToolContext, p string) string {
	if filepath.IsAbs(p) || tc == nil || tc.WorkingDir == "" {
		return p
	}
	return filepath.Join(tc.WorkingDir, p)
}

// workingDirMissingNotice is the shared wording for "the directory we were told
// to run in is gone". Kept in one place so the sync and the managed bash paths
// cannot drift apart — the model has to be able to recognise the condition from
// the text alone.
const workingDirMissingNotice = "工作目录 %s 不存在（任务目录已被删除或清理）；为避免命令在错误的目录里执行，本次未运行。"

// workingDirNotDirNotice covers the other way chdir fails: the path is there but
// is a file. It is deliberately NOT the "has been cleaned up" wording — telling
// the model its task directory was deleted when in fact it named a file would
// send it chasing the wrong cause (caught by TestF152WorkingDirIsAFileIsNotMisreported).
const workingDirNotDirNotice = "工作目录 %s 不是目录；为避免命令在错误的目录里执行，本次未运行。"

// workingDirMissingHint names a directory the caller can retry in. Only
// taskWorkspaceDir offers one (the deleted <workDir>/tasks/<taskID> subtree has a
// surviving ancestor); everywhere else the answer is to name an explicit dir, so
// the hint says that rather than leaving the model to guess.
func workingDirMissingHint(workDir string) string {
	if fallback := taskWorkspaceDir(workDir); fallback != "" {
		return fmt.Sprintf("该任务的工作区目录 %s 仍存在，可将其作为显式工作目录重试。", fallback)
	}
	return "请改用仍然存在的目录重试。"
}

// workingDirForExec validates a directory before it is handed to exec.Cmd.Dir.
//
// exec.Cmd.Dir is applied as a chdir in the child. When the directory no longer
// exists that chdir fails and the command never runs at all — the model gets a
// bare `[failed to run: chdir <path>: ...]` with no indication that the cause is
// engine-side, so it retries the same command, or worse concludes the tool is
// broken (F152).
//
// The fix is deliberately NOT a silent chdir into some other directory: a
// fallback directory would make the command run somewhere the model does not
// expect — shell state, git context and every relative path would silently mean
// something else, which is how "the command worked" turns into a corrupted
// artifact in the wrong task's workspace. The engine refuses and says why,
// naming a directory that does exist so the retry is one step away.
//
// Only "the directory is gone" is treated here. Any other stat failure
// (permissions, an I/O error) is passed through to exec so it surfaces with its
// own real error instead of being mislabelled as "cleaned up".
func workingDirForExec(dir string) (string, string) {
	if dir == "" {
		return "", "" // unset = inherit the process CWD, as before
	}
	st, err := os.Stat(dir)
	if err == nil {
		if st.IsDir() {
			return dir, ""
		}
		return "", fmt.Sprintf(workingDirNotDirNotice+"\n", dir) + workingDirMissingHint(dir)
	}
	if os.IsNotExist(err) {
		return "", fmt.Sprintf(workingDirMissingNotice+"\n", dir) + workingDirMissingHint(dir)
	}
	return dir, "" // let exec report the real error
}

// taskWorkspaceDir returns the task workspace for a per-task agent working
// directory, or "" when dir does not have the shape
// <workDir>/tasks/<taskID>[/i<intentID>]. ARTEX's planner runs in the first
// form and its workers in the second (agent.ensureRunDir), and that subtree is
// exactly what a task delete renames away (server.stageTaskFiles) while a
// planner/worker turn may still be in flight — the reported F152 condition.
func taskWorkspaceDir(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	taskID := filepath.Base(abs)
	if taskID == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(taskID, "i"); ok && rest != "" {
		if _, err := strconv.ParseInt(rest, 10, 64); err == nil {
			abs = filepath.Dir(abs)
			taskID = filepath.Base(abs)
		}
	}
	if _, err := strconv.ParseInt(taskID, 10, 64); err != nil {
		return ""
	}
	workspace := filepath.Dir(abs)
	if filepath.Base(workspace) != "tasks" {
		return ""
	}
	// Only name it when it still exists: pointing the model at a second missing
	// directory just buys another failed call.
	if st, err := os.Stat(workspace); err != nil || !st.IsDir() {
		return ""
	}
	return workspace
}

// truncate trims s to max characters, keeping head and tail. Cuts are moved to
// rune boundaries: a byte cut can split a multi-byte character and emit invalid
// UTF-8, which the JSON writer turns into U+FFFD and a Postgres text column
// rejects outright (R75).
func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	half := max / 2
	head := s[:runeFloor(s, half)]
	tail := s[runeCeil(s, len(s)-half):]
	return head + fmt.Sprintf("\n\n... [%d characters truncated] ...\n\n", len(s)-max) + tail
}

// runeFloor returns the largest index <= i that starts a rune.
func runeFloor(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// runeCeil returns the smallest index >= i that starts a rune.
func runeCeil(s string, i int) int {
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// trimTrailingIncompleteUTF8 drops a trailing truncated multi-byte UTF-8
// sequence when a fixed-byte read stops mid-character (NT-04).
func trimTrailingIncompleteUTF8(s string) string {
	n := len(s)
	if n == 0 {
		return s
	}
	start := n - 1
	for start > 0 && n-start < utf8.UTFMax && !utf8.RuneStart(s[start]) {
		start--
	}
	if utf8.RuneStart(s[start]) && !utf8.FullRuneInString(s[start:]) {
		return s[:start]
	}
	return s
}
