//go:build unix

package main

import "syscall"

// fatalListenErrnos is the set of bind(2)/socket(2) failures that a relaunch
// reproduces exactly, expressed as the platform's own named constants.
//
// Why not the literal Linux numbers (98/99/13/1/9/22/97) the first version used:
// ARTEX also ships and runs on macOS (build.sh RELEASE_TARGETS_DEFAULT carries
// darwin/amd64 and darwin/arm64, and darwin goes through this very start.sh), and
// Darwin numbers three of them the other way round — EAFNOSUPPORT=47,
// EADDRINUSE=48, EADDRNOTAVAIL=49. A literal Linux table therefore classified
// "port already in use" on macOS as transient, which is exactly the infinite
// 1→2→4…60s restart storm the ExitStartup split was introduced to remove.
//
// Appending 47/48/49 to the literal table is not a fix either: on Linux those are
// EL3RST/ELNRNG/EUNATCH, so the same list cannot be right on both. syscall's
// constants are resolved per GOOS at compile time, so this one list is correct on
// every Unix Go supports. Windows gets its own file (listen_errno_windows.go)
// because it reports Winsock codes instead.
//
// EADDRNOTAVAIL is NOT one of the two-cause errnos. R82's ocr batches B3 and B5
// each reported it as contradicting startup_error.go, which used to list it as an
// example of a *transient* condition ("a host that has not finished coming up"):
// the obvious repair looked like splitting this errno by cause. It does not need
// splitting. That claim was never true of this function — EADDRNOTAVAIL is a
// bind(2) failure, so isTransientStartupError could never see it, and the
// contradiction was in the comment, not in a classification. The comment has been
// corrected instead (see fatalStartupError), which leaves this verdict intact and
// already correct: a relaunch reproduces it exactly.
//
// Also rejected: the "the address is still being reclaimed / the interface is
// still coming up" reading. Linux reports a *pending* address as EADDRNOTAVAIL and
// a *removed* one as EINVAL, which is why the distinguishing n_netlink_check /
// `ip_nonlocal_bind` machinery exists in iproute2 rather than in the errno; that
// means the errno alone carries both "on its way in" and "never existed".
// Reclassifying it "to be safe" would therefore trade a one-line log message for
// the restart storm this table exists to prevent — and would not even fix the
// rolling deploy it would be aimed at, because the futile relaunch would bind the
// address successfully the moment it appeared and then die on the *port* instead.
//
// The genuinely transient member of this family is EADDRINUSE on a specific
// address, which Linux reports separately (where Windows collapses both into
// WSAEADDRINUSE 10048) and which this table's first entry already handles. That
// same collapse is a second reason the table stays in per-GOOS files instead of
// becoming one shared literal list.
var fatalListenErrnos = []syscall.Errno{
	syscall.EADDRINUSE,    // the port is already bound by another process
	syscall.EADDRNOTAVAIL, // address not local to this host / port outside the range
	syscall.EACCES,        // privileged port (<1024) without CAP_NET_BIND_SERVICE
	syscall.EPERM,         // firewall / SELinux / LSM denial
	syscall.EBADF,         // the listening handle was already closed
	syscall.EINVAL,        // malformed socket parameters
	syscall.EAFNOSUPPORT,  // address family the stack cannot provide (e.g. IPv6 disabled)
}
