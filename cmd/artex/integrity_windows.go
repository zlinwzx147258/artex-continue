//go:build windows

package main

// Windows implementation of the process-integrity self-check (F153).
//
// Why this exists: a real incident. artex.exe was found running with a **Low**
// integrity token (S-1-16-4096) because 16 files under the install directory had
// been given a *Low mandatory label* (`icacls <file>` →
// `Mandatory Label\Low Mandatory Level:(I)(NW)`). Windows copies a file's label
// onto the token of any process created from it, so the process became Low and
// every worker shell it spawned inherited Low — silently. There was no warning
// anywhere: the app started, listened, and logged nothing unusual, while worker
// tools failed for reasons that look unrelated to integrity (cannot write to
// Medium locations, cannot open other processes for write — memory-read/injection
// tooling — and UAC file/registry virtualization kicking in).
//
// Measured on this host (not assumed):
//   - a Low-labeled copy really does start Low: label Low → token S-1-16-4096,
//     unlabeled copy in the same directory → S-1-16-8192 (Medium).
//   - the label, not parent inheritance, is what does it: the launching shell was
//     Medium while the Low-labeled child still came up Low.
//
// This file only *reads and reports*. Changing the level is a separate, explicitly
// requested action — see applyIntegrityPolicy in the same file.
//
// Implementation note: uses syscall.NewLazyDLL + SyscallN rather than
// golang.org/x/sys/windows. x/sys is only an *indirect* module dependency here, so
// importing it would promote it to a direct dependency and require a go.mod edit;
// the project rule for this fork is "no new dependencies". syscall already provides
// OpenProcessToken/GetTokenInformation/SID; only the two calls Go's syscall package
// does not wrap (GetTokenInformation is wrapped, SetTokenInformation is not) go
// through proc handles. This mirrors server/diskguard_windows.go.

import (
	"fmt"
	"log"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"github.com/Autumn-27/artex/config"
)

// currentProcessHandle returns the pseudo-handle for this process. syscall exposes
// GetCurrentProcess() as a two-value call, so the (never failing) error is dropped
// here once rather than at each call site.
func currentProcessHandle() syscall.Handle {
	h, _ := syscall.GetCurrentProcess()
	return h
}

// integrityPlatformSupported reports whether this platform has the concept of a
// process integrity level at all. Only Windows does.
const integrityPlatformSupported = true

// tokenIntegrityLevel is TOKEN_INFORMATION_CLASS::TokenIntegrityLevel (winnt.h).
const tokenIntegrityLevel = 25

// Well-known integrity RIDs (winnt.h SECURITY_MANDATORY_*_RID).
const (
	integrityUntrustedRID = 0x0000 // S-1-16-0
	integrityLowRID       = 0x1000 // S-1-16-4096
	integrityMediumRID    = 0x2000 // S-1-16-8192
	integrityHighRID      = 0x3000 // S-1-16-12288
	integritySystemRID    = 0x4000 // S-1-16-16384
	integrityProtectedRID = 0x5000 // S-1-16-20480
)

var (
	integrityAdvapi32 = syscall.NewLazyDLL("advapi32.dll")

	procGetTokenInformation = integrityAdvapi32.NewProc("GetTokenInformation")
	procSetTokenInformation = integrityAdvapi32.NewProc("SetTokenInformation")
)

// sidAndAttributes / tokenMandatoryLabel mirror TOKEN_MANDATORY_LABEL
// (a SID_AND_ATTRIBUTES whose Sid points at the integrity SID).
type sidAndAttributes struct {
	Sid        *syscall.SID
	Attributes uint32
}

type tokenMandatoryLabel struct {
	Label sidAndAttributes
}

// integrityLevel is the process integrity level as a resolved RID + display name.
type integrityLevel struct {
	RID  uint32 // last sub-authority, e.g. 0x1000 for Low
	Name string // "Untrusted" / "Low" / "Medium" / "High" / "System" / "Protected" / "S-1-16-<rid>"
	SID  string // full SID string, e.g. "S-1-16-4096"
}

// AtLeastMedium is the only predicate the self-check actually branches on: below
// Medium the worker shell loses writes to Medium locations and cross-process write
// access (memory read/inject tooling), and UAC virtualization starts redirecting
// file/registry writes.
func (l integrityLevel) AtLeastMedium() bool { return l.RID >= integrityMediumRID }

// String renders the level the way the operator sees it in icacls output.
func (l integrityLevel) String() string { return fmt.Sprintf("%s (%s)", l.Name, l.SID) }

// integrityLevelName maps an integrity RID to its Windows display name.
//
// Deliberately a plain switch rather than a SID lookup: the mapping is a fixed
// well-known table, and the ranges between the named values are valid too
// (Windows permits any RID ≥ 0x1000 in steps of 0x1000), hence the default.
func integrityLevelName(rid uint32) string {
	switch rid {
	case integrityUntrustedRID:
		return "Untrusted"
	case integrityLowRID:
		return "Low"
	case integrityMediumRID:
		return "Medium"
	case integrityHighRID:
		return "High"
	case integritySystemRID:
		return "System"
	case integrityProtectedRID:
		return "Protected"
	}
	if rid > integrityMediumRID {
		return fmt.Sprintf("above-Medium (S-1-16-%d)", rid)
	}
	return fmt.Sprintf("below-Medium (S-1-16-%d)", rid)
}

// classifyIntegrity turns a raw integrity RID + SID string into an integrityLevel.
//
// Split out from the Win32 call on purpose so the *decision* logic is unit-testable
// without needing a Low-integrity test process: this host's test binary is Medium,
// so no test can produce a real Low token, but every RID case can be fed in here.
func classifyIntegrity(rid uint32, sid string) integrityLevel {
	return integrityLevel{RID: rid, Name: integrityLevelName(rid), SID: sid}
}

// parseIntegrityRID returns the last sub-authority of a SID, which for an integrity
// SID (S-1-16-<rid>) is the integrity RID itself.
//
// A SID is laid out as: revision(1) subAuthorityCount(1) identifierAuthority(6)
// subAuthority[n](4 each, little-endian). syscall.SID is an opaque struct, so the
// bytes are read through Len(), which is exactly 8+4*n.
func parseIntegrityRID(sid *syscall.SID) (uint32, bool) {
	if sid == nil {
		return 0, false
	}
	n := sid.Len()
	if n < 12 || n > 68 {
		return 0, false
	}
	b := unsafe.Slice((*byte)(unsafe.Pointer(sid)), n)
	count := int(b[1])
	if count < 1 {
		return 0, false
	}
	off := 8 + (count-1)*4
	if off+4 > len(b) {
		return 0, false
	}
	return uint32(b[off]) | uint32(b[off+1])<<8 | uint32(b[off+2])<<16 | uint32(b[off+3])<<24, true
}

// win32CallError turns a syscall.Proc/LazyProc Call's trailing value into an
// error that actually describes the failure.
//
// R103: Call returns that value as a syscall.Errno, which becomes a NON-nil
// `error` even when the failing call set no last-error — Errno(0) prints as
// "The operation completed successfully.", and a nil would render as the literal
// "%!w(<nil>)". Wrapping either with %w therefore produced a message that
// contradicts itself on the one path an operator reads to learn why the
// integrity check failed. server/diskguard_windows.go guards the same pattern
// for GetDiskFreeSpaceExW; this is the shared form of that guard.
func win32CallError(op string, callErr error) error {
	if callErr == nil {
		return fmt.Errorf("%s: 调用失败且系统未返回错误码", op)
	}
	if errno, ok := callErr.(syscall.Errno); ok && errno == 0 {
		return fmt.Errorf("%s: 调用失败且系统未返回错误码（last-error 为 0）", op)
	}
	return fmt.Errorf("%s: %w", op, callErr)
}

// currentIntegrityLevel reads this process's own integrity level from its primary
// token via GetTokenInformation(TokenIntegrityLevel).
//
// Read-only: opens the token with TOKEN_QUERY only.
func currentIntegrityLevel() (integrityLevel, error) {
	var tok syscall.Token
	if err := syscall.OpenProcessToken(currentProcessHandle(), syscall.TOKEN_QUERY, &tok); err != nil {
		return integrityLevel{}, fmt.Errorf("OpenProcessToken(TOKEN_QUERY): %w", err)
	}
	defer tok.Close()

	// Size probe. GetTokenInformation reports the required length in returnedLen;
	// it returns FALSE with ERROR_INSUFFICIENT_BUFFER, which is expected here.
	var needed uint32
	procGetTokenInformation.Call(uintptr(tok), tokenIntegrityLevel, 0, 0,
		uintptr(unsafe.Pointer(&needed)))
	minLen := uint32(unsafe.Sizeof(tokenMandatoryLabel{}))
	if needed < minLen || needed > 1<<16 {
		needed = minLen
	}
	buf := make([]byte, needed)
	ret, _, callErr := procGetTokenInformation.Call(uintptr(tok), tokenIntegrityLevel,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(needed), uintptr(unsafe.Pointer(&needed)))
	if ret == 0 {
		return integrityLevel{}, win32CallError("GetTokenInformation(TokenIntegrityLevel)", callErr)
	}

	lbl := (*tokenMandatoryLabel)(unsafe.Pointer(&buf[0]))
	if lbl.Label.Sid == nil {
		return integrityLevel{}, fmt.Errorf("GetTokenInformation(TokenIntegrityLevel): 返回的 SID 为空")
	}
	sid, err := lbl.Label.Sid.String()
	if err != nil {
		// Still useful without the string form: fall back to a printable RID.
		rid, ok := parseIntegrityRID(lbl.Label.Sid)
		if !ok {
			return integrityLevel{}, fmt.Errorf("SID.String: %w", err)
		}
		return classifyIntegrity(rid, fmt.Sprintf("S-1-16-%d", rid)), nil
	}
	rid, ok := parseIntegrityRID(lbl.Label.Sid)
	if !ok {
		return integrityLevel{}, fmt.Errorf("无法从完整性 SID %s 解析 RID", sid)
	}
	return classifyIntegrity(rid, sid), nil
}

// setCurrentIntegrityLevel attempts to rewrite this process's own integrity level.
//
// Measured on this host, because the privilege story is the whole point:
//
//	Medium → Low   succeeds without any special privilege (a process may always
//	               lower its own integrity)
//	Low    → Medium FAILS with ERROR_PRIVILEGE_NOT_HELD ("A required privilege is
//	               not held by the client") for a non-elevated token. Raising the
//	               integrity of a token requires SeTcbPrivilege (or an elevated
//	               token holding write access to it).
//
// So the failure path is a first-class outcome, not an afterthought: callers must
// surface the error, never swallow it.
func setCurrentIntegrityLevel(rid uint32) error {
	var tok syscall.Token
	// TOKEN_ADJUST_DEFAULT is the documented access right for TokenIntegrityLevel.
	if err := syscall.OpenProcessToken(currentProcessHandle(),
		syscall.TOKEN_QUERY|syscall.TOKEN_ADJUST_DEFAULT, &tok); err != nil {
		return fmt.Errorf("OpenProcessToken(TOKEN_ADJUST_DEFAULT): %w", err)
	}
	defer tok.Close()

	// Build S-1-16-<rid> by hand: revision 1, one sub-authority, identifier
	// authority {0,0,0,0,0,16} (SECURITY_MANDATORY_LABEL_AUTHORITY), then the RID
	// little-endian. 12 bytes total, matching the layout parseIntegrityRID reads.
	var sidBuf [12]byte
	sidBuf[0] = 1  // SID_REVISION
	sidBuf[1] = 1  // SubAuthorityCount
	sidBuf[7] = 16 // IdentifierAuthority[5] = 16
	sidBuf[8] = byte(rid)
	sidBuf[9] = byte(rid >> 8)
	sidBuf[10] = byte(rid >> 16)
	sidBuf[11] = byte(rid >> 24)

	lbl := tokenMandatoryLabel{
		Label: sidAndAttributes{Sid: (*syscall.SID)(unsafe.Pointer(&sidBuf[0]))},
	}
	ret, _, callErr := procSetTokenInformation.Call(uintptr(tok), tokenIntegrityLevel,
		uintptr(unsafe.Pointer(&lbl)), unsafe.Sizeof(lbl))
	if ret == 0 {
		return win32CallError(fmt.Sprintf("SetTokenInformation(TokenIntegrityLevel, S-1-16-%d)", rid), callErr)
	}
	return nil
}

// IntegrityPolicy is the resolved request from config: what to do, not what the
// current level is.
type IntegrityPolicy int

const (
	// integrityPolicyCurrent leaves the inherited level alone (default).
	integrityPolicyCurrent IntegrityPolicy = iota
	// integrityPolicyMedium keeps the process at Medium or above, raising it and
	// reporting loudly if that is not possible.
	integrityPolicyMedium
	// integrityPolicyLow lowers the process to Low, sandboxing the worker shells.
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

// resolveIntegrityPolicy maps the config string onto a policy.
//
// An unrecognised value is an error rather than a silent fallback to the default:
// a typo like "mediun" in a security setting must not quietly mean "do nothing".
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

// integrityAdvisory is the *pure* decision + wording core of the self-check: given a
// level and the executable path, it returns the operator-facing advisory lines, or nil
// when nothing is wrong.
//
// Kept free of Win32 and of logging on purpose. This host's test binary is Medium, so
// no unit test can obtain a real Low token — parameterising the level is the only way
// to test the below-Medium branch (and the wording) at all. checkIntegrity is then a
// thin shell: read the real level, hand it here, log the result.
func integrityAdvisory(level integrityLevel, exe string) []string {
	if level.AtLeastMedium() {
		if level.RID > integrityMediumRID {
			// Over-privileged for this service: worth recording, not a failure.
			return []string{fmt.Sprintf(
				"[integrity] 注意：进程完整性高于 Medium（%s），worker shell 的权限范围超出需要。", level)}
		}
		return nil
	}
	return []string{
		fmt.Sprintf("[WARN] 进程完整性级别为 %s，低于 Medium。", level),
		"[WARN] 后果：worker 生成的 shell 无法写入 Medium 位置、无法对其它进程做写操作",
		"[WARN]       （内存读取/注入类工具会失败）、部分文件与注册表写入被 UAC 虚拟化重定向。",
		"[WARN] 常见成因：可执行文件或其所在目录带了「低完整性」强制标签（下载/解压后可能出现）。",
		fmt.Sprintf("[WARN]       自检命令：icacls \"%s\"", exe),
		fmt.Sprintf("[WARN] 修复：icacls \"%s\" /setintegritylevel Medium   然后重启本进程", exe),
	}
}

// reportIntegrityPolicy is the startup entry point called from main.go. It reads the
// configured policy, rejects an invalid value loudly, and runs the self-check.
func reportIntegrityPolicy() {
	raw := config.Integrity()
	policy, err := resolveIntegrityPolicy(raw)
	if err != nil {
		log.Printf("[ERROR] %v；按 current 处理（不改动进程完整性）。", err)
	}
	checkIntegrity(policy)
}

// integrityLevelReader / integrityLevelSetter are the two Win32 effects
// checkIntegrity depends on, indirected so the failure branches are testable.
//
// R103: the read-failure branch cannot be produced by a test any other way — this
// host's test binary is Medium, and no test can make OpenProcessToken fail on
// demand. Without the seam the branch that decides whether a configured sandbox
// applies at all would have zero coverage, which is how the fail-open below
// survived the batch that introduced it. Production always uses the real
// functions; the variables are only reassigned inside tests.
var (
	integrityLevelReader = currentIntegrityLevel
	integrityLevelSetter = setCurrentIntegrityLevel
)

// checkIntegrity runs the startup self-check and applies the optional policy.
//
// Ordering matters: the *observed* level is measured and reported first, before any
// policy is applied, because that observation is the incident-detection signal. If
// the policy were applied first, a "low" policy would mask a genuine file-label
// downgrade.
//
// This function never returns an error: an integrity problem is a loud warning, not
// a reason to refuse to boot (the backend is still useful at Medium/Low; refusing to
// start would turn a degraded worker into a total outage).
func checkIntegrity(policy IntegrityPolicy) {
	exe, exeErr := os.Executable()
	if exeErr != nil || exe == "" {
		exe = "(无法获取可执行文件路径)"
	}

	level, err := integrityLevelReader()
	if err != nil {
		// Detection itself failing must be visible: "no warning" would otherwise be
		// indistinguishable from "check could not run".
		log.Printf("[ERROR] 无法读取进程完整性级别，完整性自检未执行: %v", err)
		// R103: this used to `return` unconditionally, which silently skipped the
		// policy entirely — with integrity=low configured the worker sandbox simply
		// never existed, and nothing in the log said so. The two policies are not
		// symmetric here, so they are handled separately rather than by a blanket
		// early return:
		//   - low is a DOWNGRADE, and F153 measured that lowering needs no
		//     knowledge of the current level (Medium->Low succeeds unprivileged).
		//     Applying it blind is therefore safe and is what the operator asked
		//     for, so it is still attempted.
		//   - medium is an UPGRADE, and applying it blind could LOWER a process
		//     that is legitimately above Medium. It must be skipped, but skipping
		//     it loudly.
		if policy == integrityPolicyCurrent {
			return // nothing was requested; the self-check has said why it could not run
		}
		if policy == integrityPolicyMedium {
			log.Printf("[ERROR] 已配置 integrity=medium 但未应用：当前级别未知，盲目改写可能把高于 Medium 的进程降下来；"+
				"请先修复读取失败，或改用 icacls \"%s\" /setintegritylevel Medium 后重启。", exe)
			return
		}
		log.Printf("[ERROR] 已配置 integrity=low，读取级别失败不影响降级：现在尝试应用（此前会被静默跳过，沙箱实际未生效）。")
		if serr := integrityLevelSetter(integrityLowRID); serr != nil {
			log.Printf("[ERROR] integrity=low：将进程降到 Low 失败：%v", serr)
			return
		}
		log.Printf("[integrity] integrity=low：已将进程降到 Low (S-1-16-4096)。")
		log.Printf("[integrity] 注意：worker 的 shell 现在也受限 —— 无法写入 Medium 位置、无法对其它进程")
		log.Printf("[integrity]       做写操作（内存读取/注入类工具会失败）、部分写入被 UAC 虚拟化。这是沙箱的预期效果。")
		return
	}

	log.Printf("[integrity] 进程完整性级别: %s（策略 %s）", level, integrityPolicyName(policy))
	for _, line := range integrityAdvisory(level, exe) {
		log.Print(line)
	}

	applyIntegrityPolicy(policy, level, exe)
}

// applyIntegrityPolicy performs the configured, explicitly-requested change.
//
// For "medium" the honest semantics are detect → try to raise → if raising fails,
// warn loudly. Raising is *usually unnecessary* (a clean file label already yields a
// Medium process) and *usually impossible* from a non-elevated Low token, so the
// failure branch carries the actionable fix rather than pretending success.
func applyIntegrityPolicy(policy IntegrityPolicy, current integrityLevel, exe string) {
	switch policy {
	case integrityPolicyCurrent:
		// Default: do not touch the token. The self-check above already reported it.
		return
	case integrityPolicyLow:
		if current.RID <= integrityLowRID {
			return // already Low (or lower) — nothing to do
		}
		if err := integrityLevelSetter(integrityLowRID); err != nil {
			log.Printf("[ERROR] integrity=low：将进程降到 Low 失败：%v", err)
			return
		}
		log.Printf("[integrity] integrity=low：已将进程降到 Low (S-1-16-4096)。")
		log.Printf("[integrity] 注意：worker 的 shell 现在也受限 —— 无法写入 Medium 位置、无法对其它进程")
		log.Printf("[integrity]       做写操作（内存读取/注入类工具会失败）、部分写入被 UAC 虚拟化。这是沙箱的预期效果。")
	case integrityPolicyMedium:
		if current.AtLeastMedium() {
			return // already there — the common, healthy case
		}
		if err := integrityLevelSetter(integrityMediumRID); err != nil {
			// Not silent, and not fatal: explain both why it failed and what to do.
			log.Printf("[ERROR] integrity=medium：当前为 %s，尝试提升到 Medium 失败：%v", current, err)
			log.Printf("[ERROR] 提升令牌完整性需要 SeTcbPrivilege（或对令牌有写权限的高完整性令牌）；")
			log.Printf("[ERROR] 普通非提权进程从 Low 提升到 Medium 会被拒（ERROR_PRIVILEGE_NOT_HELD）。")
			log.Printf("[ERROR] 修复：icacls \"%s\" /setintegritylevel Medium   然后重启本进程。", exe)
			log.Printf("[ERROR] 进程继续以 %s 运行，worker 能力受限。", current)
			return
		}
		after, err := integrityLevelReader()
		if err != nil {
			log.Printf("[integrity] integrity=medium：已提升到 Medium，但复读校验失败：%v", err)
			return
		}
		log.Printf("[integrity] integrity=medium：已提升到 %s。", after)
	}
}

// isProcessLowIntegrity reports whether the running process is configured or
// actually executing below Medium integrity on Windows. Used to surface an
// actionable integrity_warning in /api/proxy/status when Mihomo/TUN runs under
// a sandboxed Low token.
func isProcessLowIntegrity() bool {
	if strings.EqualFold(strings.TrimSpace(config.Integrity()), "low") {
		return true
	}
	lvl, err := currentIntegrityLevel()
	return err == nil && !lvl.AtLeastMedium()
}
