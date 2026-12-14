//go:build windows

package main

import "syscall"

// fatalListenErrnos is the Windows twin of the list in listen_errno_unix.go.
//
// Two things are Windows-specific here:
//
//  1. net.Listen failures carry Winsock status codes (WSAEADDRINUSE = 10048), NOT
//     the Unix errno values the Unix file uses. Matching only 98 — as the first cut
//     of fatalListenError did — left the restart loop in place on the very platform
//     start.bat targets (verified: a real run against an occupied port exited 1
//     instead of 74).
//  2. syscall.EADDRINUSE cannot be used here even though the name exists: on Windows
//     it is an *invented* CRT value (APPLICATION_ERROR+2 = 536870914) that no
//     net.Listen error ever carries, so comparing against it would silently match
//     nothing. Go's syscall package only names WSAEACCES, so the remaining codes are
//     spelled out with their Winsock names.
//
// WSAEADDRNOTAVAIL (10049) is deterministic here, and R82/F144 measured what it is
// deterministic *about*, because the obvious counter-argument is that an interface
// which has not finished coming up yet is a transient condition:
//
//   - 10049 is the code for "an address that is not valid in this context". On this
//     host it came back byte-for-byte identical on every retry for an address not
//     configured here at all (192.168.99.99, 203.0.113.7, 198.51.100.7,
//     10.255.255.1, 172.16.99.1), for a subnet/broadcast address (192.168.1.0,
//     255.255.255.255), and for a non-local IPv6 address ([2001:db8::1]).
//   - The shape that looks transient does not behave transiently either. For
//     interfaces that are DOWN but still carry a configured IPv4 (the TAP/APIPA
//     set — 169.254.x and 198.51.100.36 on a disconnected VPN adapter, "本地连接" 1–3, 以太网 2,
//     蓝牙网络连接 2), Windows still *reports* those addresses through
//     net.Interfaces/GetAdaptersAddresses, yet binding them fails with 10049
//     exactly as before; only the addresses of interfaces that are up bound
//     successfully (20/20). An address only becomes bindable when the interface
//     comes up, which is a person connecting a VPN, not a retry after seconds.
//   - Direction of the asymmetry, from startup_error.go: a wrong "transient" costs
//     one extra backoff restart of a process that was going to die again anyway, a
//     wrong "deterministic" costs permanent downtime. So "it might become valid
//     later" has to be measured, not assumed — and here the measurement says the
//     state persists.
const (
	wsaEADDRINUSE    = syscall.Errno(10048) // port already bound
	wsaEADDRNOTAVAIL = syscall.Errno(10049) // address not local to this host
	wsaEAFNOSUPPORT  = syscall.Errno(10047) // address family not supported
	wsaEINVAL        = syscall.Errno(10022) // malformed socket parameters
	wsaEBADF         = syscall.Errno(10009) // the listening handle was already closed
)

var fatalListenErrnos = []syscall.Errno{
	wsaEADDRINUSE,
	wsaEADDRNOTAVAIL,
	syscall.WSAEACCES, // 10013: privileged port without administrator rights, ACL denial
	wsaEINVAL,
	wsaEAFNOSUPPORT,
	wsaEBADF,
}
