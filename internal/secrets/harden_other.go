//go:build !linux

package secrets

// Harden makes the current process non-dumpable on Linux. It is a no-op on
// other systems.
func Harden() error { return nil }
