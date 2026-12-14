//go:build windows

package main

import "syscall"

// fatalFilesystemErrnos supplies the Windows equivalents of the POSIX
// ENOSPC / EROFS entries in fatalStartupError's deterministic list.
//
// R82 (ocr B3 #4, independently reproduced): on Windows, syscall.ENOSPC and
// syscall.EROFS are NOT the values an os.MkdirAll failure carries. Go's Windows
// syscall package defines them as *invented* CRT values
// (ENOSPC = 0x20000054, EROFS = 0x20000070 = APPLICATION_ERROR+n) — the same trap
// listen_errno_windows.go already documents for EADDRINUSE. A real MkdirAll
// failure carries a GetLastError() code, so those two comparisons could never fire
// and "disk full" / "read-only volume" silently fell through to the
// unknown-is-transient default: exit 1 and an endless 1→2→4…60 s restart storm on
// exactly the platform start.bat targets.
//
// Measured (R82): syscall.ENOTDIR == 3 and errors.Is(err, syscall.ENOTDIR) DOES
// match a real failure ("a path component is a regular file"), so ENOTDIR and
// fs.ErrPermission stay in the shared list — only the disk-full and read-only
// cases need per-GOOS values.
//
// Values are Win32 GetLastError() codes from winerror.h. They are written out
// because Go's syscall package names only a handful of ERROR_* constants
// (ERROR_ACCESS_DENIED, ERROR_PRIVILEGE_NOT_HELD, …); the names are kept in the
// comments so the numbers can be checked against the SDK.
var fatalFilesystemErrnos = []error{
	syscall.Errno(112), // ERROR_DISK_FULL — "There is not enough space on the disk"
	syscall.Errno(39),  // ERROR_HANDLE_DISK_FULL — same condition on a raw handle
	syscall.Errno(19),  // ERROR_WRITE_PROTECT — volume mounted read-only
}
