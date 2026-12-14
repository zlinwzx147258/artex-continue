package tool

// Directory-walk guards for the search tools.
//
// F233 fixed Glob's WalkDir, which was unbounded in three ways at once: it never
// looked at the caller's context (a planner round could not be interrupted), it
// had no depth cap, and it kept no file count. F234 found Grep's walk in exactly
// the same shape, one screen below.
//
// The counting and the notice text live here so a third walk-based tool cannot
// copy the unbounded version by accident, and so the cancellation check has one
// implementation instead of one per tool. Glob's own guard block (F233) is left
// where it is: it is freshly verified by f233_glob_guard_test.go and re-shaping
// it is not part of this fix. The behaviour and the notice text are the same.
//
// The caps are the shared ARTEX_GLOB_MAX_DEPTH / ARTEX_GLOB_MAX_FILES knobs F233
// introduced. They bound filesystem work for the whole search-tool family; an
// operator who sets ARTEX_GLOB_MAX_DEPTH expects every search tool to honour it,
// not just the one named in the variable. 0 (or negative, or unparsable) means
// "no limit", so the old behaviour stays reachable without a rebuild.

import (
	"context"
	"fmt"
	"strings"
)

// ctxCancelled reports whether the caller's context has fired.
//
// It probes Done — the signal that actually stops work — rather than Err. A
// custom context may report a closed Done while Err has not yet been consulted
// (and os/exec's CommandContext kills the child on Done, not on Err), so a guard
// that only asked Err could still start work the caller had already abandoned.
// A context with a nil Done can never be cancelled.
func ctxCancelled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if done := ctx.Done(); done != nil {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	return ctx.Err() != nil
}

// walkGuard accumulates what a bounded walk saw and renders the explanation for
// a result set that may be incomplete.
type walkGuard struct {
	tool     string // tool name as the model sees it, e.g. "Grep"
	unit     string // what one counted item is called, e.g. "files"
	depthEnv string // env var that disables the depth cap
	fileEnv  string // env var that disables the file cap
	maxDepth int    // 0 = unlimited
	maxFiles int    // 0 = unlimited

	files     int // counted items (files searched, not directories)
	walkErrs  int // entries the OS refused to hand over
	depthHit  bool
	capHit    bool
	cancelled bool
}

func newWalkGuard(tool, unit, depthEnv, filesEnv string, defaultDepth, defaultFiles int) *walkGuard {
	return &walkGuard{
		tool:     tool,
		unit:     unit,
		depthEnv: depthEnv,
		fileEnv:  filesEnv,
		maxDepth: globLimit(depthEnv, defaultDepth),
		maxFiles: globLimit(filesEnv, defaultFiles),
	}
}

// alreadyCancelled is the pre-walk probe: a caller that is already gone gets no
// walk at all, so a timed-out round cannot pay for a full traversal first.
func (g *walkGuard) alreadyCancelled(ctx context.Context) {
	if ctxCancelled(ctx) {
		g.cancelled = true
	}
}

// stop is the per-entry cancellation check. It must be the FIRST thing the walk
// callback does: the caller may have gone away while the previous entry was
// being read, and filepath.SkipAll is what actually ends the walk.
func (g *walkGuard) stop(ctx context.Context) bool {
	if ctxCancelled(ctx) {
		g.cancelled = true
	}
	return g.cancelled
}

// settle reconciles the guard with the context once the walk returns. A walk
// ended by SkipAll reports nil, so the context — not the error — is the truthful
// signal that the result set is short.
func (g *walkGuard) settle(ctx context.Context) {
	if ctxCancelled(ctx) {
		g.cancelled = true
	}
}

// tooDeep reports whether rel sits below the depth cap, recording the hit.
// rel is relative to the search root; depth is the number of path segments.
func (g *walkGuard) tooDeep(rel string) bool {
	if g.maxDepth <= 0 || rel == "" || rel == "." {
		return false
	}
	if globDepth(rel) > g.maxDepth {
		g.depthHit = true
		return true
	}
	return false
}

// take admits one item for processing and reports whether the cap is reached.
// It checks BEFORE counting, so `files` stays exactly the number of items the
// tool actually searched: a cap of N means N searched items, not N+1, and the
// "after %d files" wording in an interrupted notice can never overstate the work
// that was done. Only work actually performed is charged, so a narrow glob/type
// filter is not billed for the files it skipped over.
func (g *walkGuard) take() bool {
	if g.maxFiles > 0 && g.files >= g.maxFiles {
		g.capHit = true
		return true
	}
	g.files++
	return false
}

// notice is the block appended to the tool output, or "" when nothing was hit.
// Each Sprintf has exactly one format argument list — no nested Sprintf, so the
// "%!d" class of formatting bug cannot appear here.
func (g *walkGuard) notice() string {
	var out []string
	if g.cancelled {
		out = append(out, fmt.Sprintf(
			"[%s interrupted: the caller cancelled or timed out after %d %s; results are incomplete]",
			g.tool, g.files, g.unit))
	}
	if g.depthHit {
		out = append(out, fmt.Sprintf(
			"[%s reached its depth limit of %d levels; deeper directories were not scanned. Set %s=0 for an unlimited walk]",
			g.tool, g.maxDepth, g.depthEnv))
	}
	if g.capHit {
		out = append(out, fmt.Sprintf(
			"[%s reached its file cap of %d %s; results are truncated. Set %s=0 for an unlimited walk]",
			g.tool, g.maxFiles, g.unit, g.fileEnv))
	}
	if g.walkErrs > 0 {
		out = append(out, fmt.Sprintf(
			"[%s skipped %d entries it could not read (permission denied or path too long)]",
			g.tool, g.walkErrs))
	}
	return strings.Join(out, "\n")
}
