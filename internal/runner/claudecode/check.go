package claudecode

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Health is what `firehose doctor` reports about the driver.
type Health struct {
	Version       string // as printed by `claude --version`
	Mode          string // ModeRestricted or ModeBare
	SandboxOK     bool   // whether SandboxedFull runs can start here
	SandboxDetail string
}

// Check finds the binary, reads its version and probes the sandbox. It makes
// no model call and costs nothing. An error means the binary is unusable; a
// sandbox that cannot start is reported in Health, not as an error.
func (d *Driver) Check(ctx context.Context) (Health, error) {
	bin, err := exec.LookPath(d.Bin)
	if err != nil {
		return Health{}, fmt.Errorf("%w: %q: %v", ErrNotFound, d.Bin, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return Health{}, fmt.Errorf("%w: %s --version: %v", ErrExit, bin, err)
	}
	h := Health{Version: strings.TrimSpace(string(out)), Mode: d.mode()}
	h.SandboxOK, h.SandboxDetail = d.sandboxProbe()
	return h, nil
}

// sandboxProbe reports whether Claude Code's built-in sandbox can run commands
// on this machine, without starting Claude Code. On Linux it repeats what
// Claude Code does itself: bubblewrap with fresh user, network and pid
// namespaces and no capabilities, and inside it the nested user namespace that
// the seccomp helper (apply-seccomp) sets up before every command. Claude Code
// only tests the first half at startup; where the second half is forbidden,
// the session starts and then every single command fails.
//
// The probe decides whether a run is worth starting. That the sandbox is
// actually on is checked separately, from the session's init event.
func (d *Driver) sandboxProbe() (bool, string) {
	if d.probe != nil {
		return d.probe()
	}
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			return false, "sandbox-exec not found"
		}
		return true, "seatbelt (sandbox-exec present; not exercised)"
	case "linux":
	default:
		return false, "Claude Code has no sandbox on " + runtime.GOOS
	}
	for _, bin := range []string{"bwrap", "socat"} {
		if _, err := exec.LookPath(bin); err != nil {
			return false, bin + " not found on PATH; install bubblewrap and socat"
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	base := []string{"--unshare-user", "--unshare-net", "--unshare-pid", "--dev-bind", "/", "/", "--cap-drop", "ALL"}
	run := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "bwrap", append(slices.Clone(base), args...)...).CombinedOutput()
		return strings.Join(strings.Fields(string(out)), " "), err
	}

	if d.AllowUnixSockets {
		if out, err := run("--proc", "/proc", "--disable-userns", "--", "/bin/true"); err != nil {
			return false, fmt.Sprintf("bubblewrap cannot start: %v: %s", err, out)
		}
		return true, "bubblewrap; seccomp helper skipped (AllowUnixSockets): host unix sockets are reachable from the sandbox"
	}
	if out, err := run("--proc", "/proc", "--", "/bin/true"); err != nil {
		return false, fmt.Sprintf("bubblewrap cannot start: %v: %s", err, out)
	}
	if _, err := exec.LookPath("unshare"); err != nil {
		return true, "bubblewrap; nested user namespace not probed (unshare not found)"
	}
	if out, err := run("--cap-add", "CAP_SETFCAP", "--proc", "/proc", "--", "unshare", "--user", "--map-root-user", "/bin/true"); err != nil {
		return false, fmt.Sprintf("bubblewrap starts, but a nested user namespace cannot be set up inside it (%v: %s). "+
			"Claude Code's seccomp helper needs one, so every sandboxed command would fail. "+
			"On Ubuntu the cause is AppArmor (the bwrap-userns-restrict profile, kernel.apparmor_restrict_unprivileged_userns=1). "+
			"Lift that restriction, or set sandbox.allow_unix_sockets: true in the operator config to run without the seccomp helper (weaker: see README)", err, out)
	}
	return true, "bubblewrap with seccomp helper"
}
