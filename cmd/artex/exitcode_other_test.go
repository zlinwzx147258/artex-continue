//go:build !unix && !windows

package main

import "syscall"

// Platforms ARTEX does not ship. The errno table is empty there (see
// listen_errno_other.go), so these merely keep the shared test compiling; the
// table assertions in exitcode_test.go only cover the shipping platforms.
func platformAddrInUse() syscall.Errno      { return syscall.Errno(0) }
func platformAddrNotAvail() syscall.Errno   { return syscall.Errno(0) }
func platformAccessDenied() syscall.Errno   { return syscall.Errno(0) }
func platformAFNoSupport() syscall.Errno    { return syscall.Errno(0) }
func platformOpNotPermitted() syscall.Errno { return syscall.Errno(0) }
