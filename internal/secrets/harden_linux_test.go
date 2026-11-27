package secrets

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// TestHarden re-executes the test binary so that the test process itself
// stays dumpable.
func TestHarden(t *testing.T) {
	if os.Getenv("FIREHOSE_TEST_HARDEN") == "1" {
		if err := Harden(); err != nil {
			t.Fatal(err)
		}
		if d, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || d != 0 {
			t.Fatalf("PR_GET_DUMPABLE = %d, %v; want 0", d, err)
		}
		// The /proc files of a non-dumpable process belong to root.
		fi, err := os.Stat("/proc/self/environ")
		if err != nil {
			t.Fatal(err)
		}
		if uid := fi.Sys().(*syscall.Stat_t).Uid; uid != 0 {
			t.Fatalf("/proc/self/environ owned by uid %d, want 0", uid)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHarden$", "-test.v")
	cmd.Env = append(os.Environ(), "FIREHOSE_TEST_HARDEN=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hardened child failed: %v\n%s", err, out)
	}
	if d, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || d != 1 {
		t.Errorf("test process: PR_GET_DUMPABLE = %d, %v; want 1", d, err)
	}
}
