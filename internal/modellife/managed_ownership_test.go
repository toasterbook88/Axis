package modellife

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestLegacyOwnershipRefusesUnavailableLinuxHostView(t *testing.T) {
	for _, test := range []struct {
		name string
		proc string
	}{
		{"missing", "return 1"},
		{"namespace relative", "printf '%s\\n' '0::/../init.scope'"},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := fmt.Sprintf(`
uname() { printf 'Linux\n'; }
cat() { case "$1" in /proc/1/comm) printf 'systemd\n' ;; /proc/1/cgroup) %s ;; esac; }
`, test.proc) + LegacyOwnershipGuard + fmt.Sprintf("_axis_pid_is_unmanaged %d && echo unexpected-action", os.Getpid())
			cmd := exec.Command("/bin/sh", "-c", script)
			cmd.Env = append(os.Environ(), "_axis_target_os=Darwin")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), LegacyOwnershipUnknownMarker) ||
				strings.Contains(string(out), "unexpected-action") {
				t.Fatalf("unqualified Linux cgroup view reached mutation: %v, %s", err, out)
			}
		})
	}
}

func TestLegacyOwnershipDistinguishesHiddenAndGonePIDs(t *testing.T) {
	for _, test := range []struct {
		result string
		marker string
	}{
		{"Operation not permitted", LegacyOwnershipUnknownMarker},
		{"No such process", "fixture-pid-is-gone"},
	} {
		script := fmt.Sprintf(`
uname() { printf 'Linux\n'; }
cat() { case "$1" in /proc/1/comm) printf 'systemd\n' ;; /proc/1/cgroup) printf '0::/init.scope\n' ;; esac; }
kill() { printf 'kill: %%s\n' %s >&2; return 1; }
`, shellQuote(test.result)) + LegacyOwnershipGuard + "_axis_pid_is_unmanaged 2147483646 || echo fixture-pid-is-gone"
		out, _ := exec.Command("/bin/sh", "-c", script).CombinedOutput()
		if !strings.Contains(string(out), test.marker) {
			t.Errorf("liveness result %q was not classified correctly: %s", test.result, out)
		}
	}
}

func TestLegacyOwnershipAcceptsHybridInitScope(t *testing.T) {
	for _, test := range []struct {
		name   string
		init   string
		allows bool
	}{
		{"unified", `0::/init.scope`, true},
		{"hybrid", `12:pids:/init.scope\n1:name=systemd:/init.scope\n0::/init.scope`, true},
		{"legacy only", `12:pids:/init.scope\n1:name=systemd:/init.scope`, false},
		{"hybrid with relative path", `1:name=systemd:/../x\n0::/init.scope`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := fmt.Sprintf(`
uname() { printf 'Linux\n'; }
cat() { case "$1" in /proc/1/comm) printf 'systemd\n' ;; /proc/1/cgroup) printf '%s\n' ;; *) printf '0::/user.slice/ordinary.service\n' ;; esac; }
`, test.init) + LegacyOwnershipGuard + fmt.Sprintf("_axis_pid_is_unmanaged %d && echo fixture-allowed", os.Getpid())
			out, _ := exec.Command("/bin/sh", "-c", script).CombinedOutput()
			if got := strings.Contains(string(out), "fixture-allowed"); got != test.allows {
				t.Fatalf("PID 1 view %q allowed=%v, want %v: %s", test.init, got, test.allows, out)
			}
		})
	}
}

func TestLegacyOwnershipRefusesSystemScopeUserManagers(t *testing.T) {
	for _, unit := range []string{"user@1000.service", "user-runtime-dir@1000.service"} {
		prelude := fmt.Sprintf(`systemctl() { printf '%%s\n' %s; }
`, shellQuote(unit)) + LegacyOwnershipGuard
		script := prelude + "_axis_resolve_legacy_unit --system " + shellQuote(unit) + " && echo unexpected-action"
		out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
		if err == nil || !strings.Contains(string(out), LegacyOwnershipUnknownMarker) || strings.Contains(string(out), "unexpected-action") {
			t.Fatalf("system-scope %s was accepted: %v, %s", unit, err, out)
		}
		user := prelude + "_axis_resolve_legacy_unit --user " + shellQuote(unit) + " && echo unexpected-action"
		if out, err := exec.Command("/bin/sh", "-c", user).CombinedOutput(); err != nil || !strings.Contains(string(out), "unexpected-action") {
			t.Fatalf("user-scope %s should resolve: %v, %s", unit, err, out)
		}
	}
}
