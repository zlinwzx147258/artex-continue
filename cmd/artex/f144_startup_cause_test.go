//go:build windows || unix

package main

import (
	"errors"
	"net"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// F144 · the "startup layer contradicts itself" defect, reported INDEPENDENTLY by
// ocr batches B3 (listen_errno_windows.go:23) and B5 (listen_errno_unix.go:25).
//
// The report was that EADDRNOTAVAIL / WSAEADDRNOTAVAIL is fatal in
// fatalListenError while startup_error.go:82 named it as an example of a
// *transient* condition — the same errno, two opposite verdicts. R82 confirmed the
// contradiction and deliberately did not touch it ("runtime policy change —
// recommend adjudicating together with R78's 55P03").
//
// F144 adjudication, and the reason the fix is a comment rather than a
// reclassification: the two verdicts never actually disagreed. EADDRNOTAVAIL is a
// bind(2) failure, so it is an input to fatalListenError only;
// isTransientStartupError could not see it even if it wanted to. The wrong text was
// the *example list in a comment about ordering*, not a classification. Measured
// here, that verdict is also the correct one: the failure has no temporary form.
//
// These tests pin the measured facts, so a later "it might be transient, be safe"
// edit has to argue with evidence instead of with the errno's name. The measurement
// itself needs addresses this host does not own and cannot fake, so each case skips
// rather than fails when the environment cannot supply one (see the skip reasons).

// TestF144AddrNotAvailIsFatalAndNotTransient pins the split the two files must
// agree on. Before the comment fix this failed on nothing — it is a guard against
// "fixing" the report in the other direction, by moving the errno into the
// transient set, which would re-open the restart storm the ExitStartup split
// exists to remove.
func TestF144AddrNotAvailIsFatalAndNotTransient(t *testing.T) {
	err := listenErrno(platformAddrNotAvail())

	if isTransientStartupError(err) {
		t.Errorf("isTransientStartupError(%v) = true —— EADDRNOTAVAIL 被判成连接层瞬时故障。\n"+
			"它只可能是 bind(2) 的失败，而它的每一种成因都随重跑复现（见 f144 实测：\n"+
			"非本机地址 / 网段地址 / 广播地址 / 未启用网卡的地址），判成瞬时只会换来\n"+
			"1→2→4…60s 的重启风暴，且地址真的出现时会在端口上再死一次。", err)
	}
	if !fatalListenError(err) {
		t.Errorf("fatalListenError(%v) = false —— EADDRNOTAVAIL 必须判为确定失败(exit 74)，\n"+
			"否则绑定一个本机不存在的地址会变成无限退避重启。", err)
	}
	// The two classifiers must not be able to disagree about it: this errno is not
	// a member of the startup-error set, so the contradiction B3/B5 reported cannot
	// recur through a genuine double classification.
	if fatalStartupError(err) {
		t.Errorf("fatalStartupError(%v) = true —— EADDRNOTAVAIL 属于监听分支，不该走到启动分类器", err)
	}
}

// TestF144NotLocalAddressReproducesEveryTime is the "permanent" half of the
// measurement, done against a real net.Listen rather than a synthesized errno: a
// plausible-looking address this host does not have must fail identically on every
// attempt. 192.168.99.99 is the example R82 used; port 0 keeps the test from
// holding a port anyone needs.
func TestF144NotLocalAddressReproducesEveryTime(t *testing.T) {
	const addr = "192.168.99.99:0"
	if hostHasAddress(t, "192.168.99.99") {
		t.Skip("本机真的配了 192.168.99.99 —— 这个用例需要「本机没有的地址」")
	}

	var first syscall.Errno
	for i := 0; i < 3; i++ {
		l, err := net.Listen("tcp", addr)
		if err == nil {
			l.Close()
			t.Fatalf("net.Listen(%q) 竟然成功了 —— 前提失效，本机现在有这个地址", addr)
		}
		var errno syscall.Errno
		if !errors.As(err, &errno) {
			t.Fatalf("net.Listen(%q) 的错误里没有 errno：%v（%T）", addr, err, err)
		}
		if !errors.Is(err, platformAddrNotAvail()) {
			t.Fatalf("net.Listen(%q) 的 errno = %d，本平台 platformAddrNotAvail() = %d —— 本用例的前提失效",
				addr, uintptr(errno), uintptr(platformAddrNotAvail()))
		}
		if i == 0 {
			first = errno
		} else if errno != first {
			t.Fatalf("第 %d 次尝试得到 errno=%d，首次是 %d —— 结论不稳定", i+1, uintptr(errno), uintptr(first))
		}
	}
	// And the verdict that errno produces is the fatal one.
	if !fatalListenError(listenErrno(first)) {
		t.Errorf("fatalListenError(errno=%d) = false，但这是确定失败", uintptr(first))
	}
}

// TestF144NoLocalAddressExists pins the other contributing cause with the same
// rigour: an address may be missing because nothing configured it (above) or
// because the interface that carries it is DOWN. The second is the shape that
// reads as transient — "the interface has not finished coming up" — so it is
// measured rather than argued.
//
// The measurement is conditional by necessity: it needs an interface that is down
// while still carrying an IPv4 address, which is this host's VPN/TAP/APIPA state
// (virtual VPN adapter, 本地连接 1–3, 以太网 2, 蓝牙网络连接 2 — all down, all still reporting
// 169.254.x). A host without that state skips; the run this fix is based on
// measured 8/8 such addresses failing with the address-not-available errno, on three
// attempts each.
func TestF144NoLocalAddressExists(t *testing.T) {
	tested := 0
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("无法枚举网卡：%v", err)
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp != 0 {
			continue // the down-interface shape is the interesting one
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil {
				continue
			}
			// Windows still REPORTS these addresses even though binding them fails;
			// that is the whole point of the case, so "the OS knows it" is not proof
			// it can be bound.
			tested++
			addr := net.JoinHostPort(ipn.IP.String(), "0")
			for i := 0; i < 2; i++ {
				l, err := net.Listen("tcp", addr)
				if err == nil {
					l.Close()
					t.Errorf("net.Listen(%q) 成功（网卡 %s 处于 down 状态）—— 实测与本用例的结论相反，"+
						"需要重新评估 WSAEADDRNOTAVAIL 是否仍该判死", addr, ifi.Name)
					break
				}
				if !errors.Is(err, platformAddrNotAvail()) {
					t.Errorf("net.Listen(%q) 的 errno 不是「地址不可用」：%v", addr, err)
					break
				}
				if fatalListenError(err) != true {
					t.Errorf("fatalListenError(%v) = false —— 未启用网卡的地址被当成瞬时故障", err)
					break
				}
			}
		}
	}
	if tested == 0 {
		t.Skip("本机没有「已 down 但仍持有 IPv4」的网卡（无 VPN/TAP/APIPA 形态）—— 该场景未验证")
	}
	t.Logf("实测 %d 个 down 网卡上的 IPv4 地址：全部以「地址不可用」失败且全部判为确定失败(exit 74)", tested)
}

// TestF144LoopbackAndWildcardStillBind is the "did not break the working path"
// guard: the fixed verdict must not have been achieved by making ordinary binds
// fail, and — the F139 lesson — both a wildcard and a loopback bind must succeed,
// since on this host those are not interchangeable. Ports are kernel-assigned.
func TestF144LoopbackAndWildcardStillBind(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:0", ":0", "[::1]:0"} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Errorf("net.Listen(%q) 失败：%v —— 常规绑定不应被这套分类影响", addr, err)
			continue
		}
		l.Close()
	}
}

// TestF144LockNotAvailableIsExplicitlyTransient pins the second half of the same
// adjudication (R78's 55P03, which R82 said to rule on together).
//
// Behaviour is deliberately unchanged: before this change fatalStartupError
// already returned false for 55P03, because its unknown-is-transient fallback
// caught it. The assertion is therefore on isTransientStartupError — the explicit
// policy — not on the outer verdict, which would pass either way. A correct outcome
// resting on an unrelated fallback is what R78 flagged; this makes it explicit so
// that tightening the fallback later cannot silently turn a lock-timeout into
// permanent downtime.
func TestF144LockNotAvailableIsExplicitlyTransient(t *testing.T) {
	err := &pgconn.PgError{
		Severity: "ERROR",
		Code:     "55P03",
		Message:  "canceling statement due to lock timeout",
	}
	if !isTransientStartupError(err) {
		t.Errorf("55P03 未被显式归入瞬时集合 —— 它现在只靠 fatalStartupError 的兜底才拿到 exit 1；\n" +
			"任何收紧兜底的改动都会让它变成 exit 74 / 永久停摆（与 db/retry.go「55P03 是瞬时竞争」相反）")
	}
	if fatalStartupError(err) {
		t.Errorf("fatalStartupError(55P03) = true —— 锁超时被判成永久启动失败")
	}
	// The outcome must be identical whether it is reached explicitly or through the
	// fallback, i.e. no exit code moves.
	if got, want := fatalStartupError(err), false; got != want {
		t.Errorf("fatalStartupError(55P03) = %v, want %v —— 本次改动不得改变退出码", got, want)
	}
}

// hostHasAddress reports whether any interface currently carries ip. It uses the
// OS's own view (net.Interfaces), which is what makes it usable as a precondition:
// if the host claims the address, the "not local" cases above cannot be run.
func hostHasAddress(t *testing.T, ip string) bool {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("无法枚举网卡：%v", err)
	}
	for _, ifi := range ifaces {
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.String() == ip {
				return true
			}
		}
	}
	return false
}
