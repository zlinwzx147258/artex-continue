//go:build !windows

package main

// Non-Windows implementation of the process-integrity self-check (F153).
//
// Unix has no integrity-level concept — there is no mandatory-label on a token that
// Windows-style mandatory integrity control would enforce; the equivalent isolation
// primitives are uid/gid separation, capabilities(7) and namespaces, none of which
// map onto S-1-16-<rid>. So this file must NOT fake it: it reports the config item as
// unsupported rather than pretending to check something.
//
// The config key still parses on Unix (config.Integrity is platform-independent) so a
// shared config.json is not a parse error off Windows. What changes is the effect:
// "current" is a true no-op, and "medium"/"low" are refused with a clear message
// instead of silently doing nothing.

import (
	"fmt"
	"log"
	"runtime"
	"strings"

	"github.com/Autumn-27/artex/config"
)

// integrityPlatformSupported reports whether this platform has the concept of a
// process integrity level at all. Only Windows does.
const integrityPlatformSupported = false

// IntegrityPolicy is the resolved request from config: what to do, not what the
// current level is.
type IntegrityPolicy int

const (
	// integrityPolicyCurrent leaves the inherited level alone (default).
	integrityPolicyCurrent IntegrityPolicy = iota
	// integrityPolicyMedium is Windows-only; refused here.
	integrityPolicyMedium
	// integrityPolicyLow is Windows-only; refused here.
	integrityPolicyLow
)

// integrityPolicyName is used in log lines so the operator can see which policy was
// actually applied (as opposed to which was merely configured).
func integrityPolicyName(p IntegrityPolicy) string {
	switch p {
	case integrityPolicyMedium:
		return "medium"
	case integrityPolicyLow:
		return "low"
	}
	return "current"
}

// resolveIntegrityPolicy maps the config string onto a policy, identically to the
// Windows twin so config validation does not diverge by platform.
func resolveIntegrityPolicy(raw string) (IntegrityPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "current":
		return integrityPolicyCurrent, nil
	case "medium":
		return integrityPolicyMedium, nil
	case "low":
		return integrityPolicyLow, nil
	}
	return integrityPolicyCurrent, fmt.Errorf("integrity 取值 %q 无效（可选 current / medium / low）", raw)
}

// reportIntegrityPolicy is the startup entry point called from main.go. It reads the
// configured policy, rejects an invalid value loudly, and runs the (empty) check.
func reportIntegrityPolicy() {
	raw := config.Integrity()
	policy, err := resolveIntegrityPolicy(raw)
	if err != nil {
		log.Printf("[ERROR] %v；按 current 处理（不改动进程完整性）。", err)
	}
	checkIntegrity(policy)
}

// checkIntegrity is the non-Windows twin of the Windows self-check.
//
// It has nothing to check, so it stays silent for the default policy. A policy that
// asks for a level change is reported as unsupported exactly once at startup —
// logging "一切正常" here would be a lie, and staying silent about an explicitly
// configured-but-ignored setting is how the original incident stayed invisible.
func checkIntegrity(policy IntegrityPolicy) {
	if policy == integrityPolicyCurrent {
		return
	}
	log.Printf("[integrity] 本平台（%s）无进程完整性级别概念，integrity=%s 不生效（该配置仅在 Windows 上有意义，且此平台未做任何改动）。",
		runtime.GOOS, integrityPolicyName(policy))
}

func isProcessLowIntegrity() bool { return false }
