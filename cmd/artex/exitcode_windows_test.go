//go:build windows

package main

import "syscall"

// On Windows the listen failures arrive as Winsock status codes, NOT as the names
// syscall.EADDRINUSE etc. — those are invented CRT values (APPLICATION_ERROR+n, i.e.
// 536870914) that no net.Listen error ever carries. Asserting syscall.EADDRINUSE
// here would test a number the runtime never produces, which is precisely how the
// original numeric table stayed broken on Windows.
func platformAddrInUse() syscall.Errno    { return wsaEADDRINUSE }
func platformAddrNotAvail() syscall.Errno { return wsaEADDRNOTAVAIL }
func platformAccessDenied() syscall.Errno { return syscall.WSAEACCES }
func platformAFNoSupport() syscall.Errno  { return wsaEAFNOSUPPORT }

// EPERM has no Winsock counterpart: an access denial on bind() arrives as
// WSAEACCES, already covered above. Returning a value the table does not contain
// would make the shared assertion fail for a condition that cannot occur here.
func platformOpNotPermitted() syscall.Errno { return syscall.WSAEACCES }
