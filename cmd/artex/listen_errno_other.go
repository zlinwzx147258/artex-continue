//go:build !unix && !windows

package main

import "syscall"

// Platforms ARTEX does not ship (plan9, js/wasm) have no errno table worth
// encoding: plan9's syscall.Errno is not even a number. An empty list is the safe
// default — the *net.AddrError branch in fatalListenError still catches a malformed
// listen address, and everything else keeps the retryable "crash" exit code rather
// than being declared permanently un-bindable.
var fatalListenErrnos []syscall.Errno
