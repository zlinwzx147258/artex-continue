//go:build unix

package main

import "syscall"

// The platform-correct errno values for the listen failures under test. They are
// built from syscall's named constants so the assertions mean the same thing on
// linux/amd64, linux/arm64, darwin/amd64 and darwin/arm64 — where the numeric
// values differ (EADDRINUSE is 98 on Linux, 48 on Darwin).
func platformAddrInUse() syscall.Errno      { return syscall.EADDRINUSE }
func platformAddrNotAvail() syscall.Errno   { return syscall.EADDRNOTAVAIL }
func platformAccessDenied() syscall.Errno   { return syscall.EACCES }
func platformAFNoSupport() syscall.Errno    { return syscall.EAFNOSUPPORT }
func platformOpNotPermitted() syscall.Errno { return syscall.EPERM }
