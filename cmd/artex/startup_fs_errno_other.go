//go:build !windows

package main

// fatalFilesystemErrnos is empty off Windows: the POSIX ENOSPC / EROFS entries
// already in fatalStartupError's shared list are the real values there, so no
// platform-specific additions are needed (see the windows twin for the rationale).
var fatalFilesystemErrnos []error
