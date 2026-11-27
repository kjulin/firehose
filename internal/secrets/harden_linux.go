package secrets

import "golang.org/x/sys/unix"

// Harden makes the current process non-dumpable (prctl(PR_SET_DUMPABLE, 0)),
// so other processes of the same user cannot read its /proc/<pid>/environ or
// memory, nor ptrace it. The flag is reset by execve, so it protects the
// harness itself, not the programs it starts. It is a no-op on other systems.
func Harden() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
