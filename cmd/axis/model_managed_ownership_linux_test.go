//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/modellife"
	"github.com/toasterbook88/axis/internal/models"
)

// Run on a disposable Linux systemd guest, never on a configured host.
func TestLegacyManagedOwnershipInDisposableVM(t *testing.T) {
	if os.Getenv("AXIS_LEGACY_OWNERSHIP_TEST") != "disposable-vm" {
		t.Skip("requires the disposable systemd qualification guest")
	}
	if os.Geteuid() != 0 {
		t.Fatal("the guest fixture driver needs root")
	}
	dir, err := os.MkdirTemp("/tmp", "axis-legacy-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(dir, "llama-server")
	if err := os.Symlink("/usr/bin/sleep", fixture); err != nil {
		t.Fatal(err)
	}
	writeModelTestExecutable(t, filepath.Join(dir, "fuser"), "#!/bin/sh\nprintf '%s\\n' \"$AXIS_FIXTURE_PIDS\"\n")
	suffix := strings.TrimPrefix(filepath.Base(dir), "axis-legacy-test-")
	managed := models.ManagedSystemdUnitPrefix + "0000000000000000000000" + suffix + ".service"
	ordinary := "axis-legacy-fixture-" + suffix + ".service"
	alias := "axis-ordinary-alias-" + suffix + ".service"
	startTestUnit(t, managed, fixture)
	startTestUnit(t, ordinary, fixture)
	managedPID, ordinaryPID := testUnitPID(t, managed), testUnitPID(t, ordinary)

	unitDir := "/usr/local/lib/systemd/system"
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasPath := filepath.Join(unitDir, alias)
	if err := os.Symlink(filepath.Join("/run/systemd/transient", managed), aliasPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(aliasPath)
		_ = exec.Command("systemctl", "daemon-reload").Run()
	})
	testNativeCommand(t, "systemctl", "daemon-reload")
	if id := testNativeCommand(t, "systemctl", "--system", "show", "--property=Id", "--value", "--", alias); id != managed {
		t.Fatalf("alias resolved to %q, expected %s", id, managed)
	}

	managedTarget := modellife.EvictTarget{PID: managedPID, Port: 49080}
	unmanagedTarget := modellife.EvictTarget{PID: ordinaryPID, Port: 49081}
	assertLegacyRefusal(t, dir, strconv.Itoa(managedPID), shellStopTarget(modellife.StopTarget{Port: 49080}), modellife.LegacyManagedOwnerMarker)
	token := strings.Join(strings.Fields(testNativeCommand(t, "ps", "-p", strconv.Itoa(managedPID), "-o", "lstart=")), " ")
	generation := modellife.StopTarget{Port: 49080, PID: managedPID, GenerationID: "fixture-generation",
		ProcessStartToken: token, Executable: fixture, ProcessOwner: "axispayload"}
	assertLegacyRefusal(t, dir, strconv.Itoa(managedPID), shellStopTarget(generation), modellife.LegacyManagedOwnerMarker)
	generation.SupervisorType, generation.SupervisorUnit = models.SupervisorSystemdSystem, alias
	assertLegacyRefusal(t, dir, strconv.Itoa(managedPID), shellStopTarget(generation), modellife.LegacyManagedOwnerMarker)
	for _, mode := range []modellife.EvictMode{modellife.EvictModeStop, modellife.EvictModeForce, modellife.EvictModeFreeze} {
		script := modellife.BuildEvictShellScript([]modellife.EvictTarget{unmanagedTarget, managedTarget}, mode)
		assertLegacyRefusal(t, dir, "", script, modellife.LegacyManagedOwnerMarker)
	}
	for _, unit := range []string{"system.slice", "*.service"} {
		script := modellife.BuildEvictShellScript([]modellife.EvictTarget{{
			SupervisorType: models.SupervisorSystemdSystem, SupervisorUnit: unit,
		}}, modellife.EvictModeFreeze)
		assertLegacyRefusal(t, dir, "", script, modellife.LegacyOwnershipUnknownMarker)
	}

	testMaskedAliasRefusal(t, dir, alias)
	ordinaryAlias := "axis-legacy-force-alias-" + suffix + ".service"
	ordinaryAliasPath := filepath.Join(unitDir, ordinaryAlias)
	if err := os.Symlink(filepath.Join("/run/systemd/transient", ordinary), ordinaryAliasPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(ordinaryAliasPath)
		_ = exec.Command("systemctl", "daemon-reload").Run()
	})
	testNativeCommand(t, "systemctl", "daemon-reload")
	aliasForce := modellife.BuildEvictShellScript([]modellife.EvictTarget{{
		SupervisorType: models.SupervisorSystemdSystem, SupervisorUnit: ordinaryAlias, PID: ordinaryPID,
	}}, modellife.EvictModeForce)
	assertLegacyRefusal(t, dir, "", aliasForce, modellife.LegacyOwnershipUnknownMarker)
	testOrdinaryForceResume(t, dir, unitDir, suffix, fixture)
	if current := testUnitPID(t, managed); current != managedPID {
		t.Fatalf("managed fixture was changed: before %d, after %d", managedPID, current)
	}
	if current := testUnitPID(t, ordinary); current != ordinaryPID {
		t.Fatalf("mixed batch changed the unmanaged fixture before refusal: before %d, after %d", ordinaryPID, current)
	}
	out, err := runGuestLegacyScript(t, dir, strconv.Itoa(ordinaryPID), shellStopTarget(modellife.StopTarget{Port: 49081}))
	if err != nil || !strings.Contains(out, modelStopMarker+"stopped") {
		t.Fatalf("ordinary port stop failed: %v, %s", err, out)
	}
	t.Log("managed cgroup, alias, masked alias, aggregate and mixed-batch guards held; unmanaged stop and force-resume worked")
}

func testMaskedAliasRefusal(t *testing.T, dir, alias string) {
	t.Helper()
	runtimeMask := filepath.Join("/run/systemd/system", alias)
	if err := os.Symlink("/dev/null", runtimeMask); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(runtimeMask)
		_ = exec.Command("systemctl", "daemon-reload").Run()
	})
	testNativeCommand(t, "systemctl", "daemon-reload")
	if state := testNativeCommand(t, "systemctl", "--system", "show", "--property=UnitFileState", "--value", "--", alias); state != "masked-runtime" {
		t.Fatalf("fixture alias did not acquire a runtime mask: %q", state)
	}
	assertLegacyRefusal(t, dir, "", modellife.BuildResumeShellScript(forceReceipt(alias)), modellife.LegacyManagedOwnerMarker)
	if link, err := os.Readlink(runtimeMask); err != nil || link != "/dev/null" {
		t.Fatalf("legacy resume cleared the mask over a managed alias: %q, %v", link, err)
	}
}

func testOrdinaryForceResume(t *testing.T, dir, unitDir, suffix, fixture string) {
	t.Helper()
	unit := "axis-legacy-plain-" + suffix + ".service"
	fragment := filepath.Join(unitDir, unit)
	body := fmt.Sprintf("[Service]\nUser=axispayload\nGroup=axispayload\nExecStart=%s 60\n", fixture)
	if err := os.WriteFile(fragment, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "stop", "--", unit).Run()
		_ = exec.Command("systemctl", "unmask", "--runtime", "--", unit).Run()
		_ = os.Remove(fragment)
		_ = exec.Command("systemctl", "daemon-reload").Run()
	})
	testNativeCommand(t, "systemctl", "daemon-reload")
	testNativeCommand(t, "systemctl", "start", "--", unit)
	pid := testUnitPID(t, unit)
	evict := modellife.BuildEvictShellScript([]modellife.EvictTarget{{
		PID: pid, SupervisorType: models.SupervisorSystemdSystem, SupervisorUnit: unit,
	}}, modellife.EvictModeForce)
	if out, err := runGuestLegacyScript(t, dir, "", evict); err != nil || !strings.Contains(out, modellife.EvictMarkerOk) {
		t.Fatalf("ordinary force eviction did not complete: %v, %s", err, out)
	}
	if state := testNativeCommand(t, "systemctl", "show", "--property=UnitFileState", "--value", "--", unit); state != "masked-runtime" {
		t.Fatalf("unmanaged unit did not retain its runtime mask: %q", state)
	}
	resume := modellife.BuildResumeShellScript(forceReceipt(unit))
	if out, err := runGuestLegacyScript(t, dir, "", resume); err != nil || !strings.Contains(out, modellife.EvictMarkerOk) {
		t.Fatalf("ordinary resume did not complete: %v, %s", err, out)
	}
	if got := testUnitPID(t, unit); got == pid {
		t.Fatalf("ordinary resume kept old PID %d", got)
	}
}

func forceReceipt(unit string) modellife.EvictionReceipt {
	return modellife.EvictionReceipt{Mode: string(modellife.EvictModeForce),
		EvictedInstances: []modellife.EvictedInstanceReceipt{{SupervisorType: models.SupervisorSystemdSystem, SupervisorUnit: unit}}}
}

func assertLegacyRefusal(t *testing.T, dir, pids, script, marker string) {
	t.Helper()
	out, err := runGuestLegacyScript(t, dir, pids, script)
	if err == nil || !strings.Contains(out, marker) || strings.Contains(out, modelStopMarker+"stopped") ||
		strings.Contains(out, modellife.EvictMarkerOk) {
		t.Fatalf("ordinary mutation was not refused with %q: %v, %s", marker, err, out)
	}
}

func runGuestLegacyScript(t *testing.T, dir, pids, script string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":/usr/sbin:/usr/bin:/sbin:/bin", "AXIS_FIXTURE_PIDS="+pids)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func startTestUnit(t *testing.T, unit, fixture string) {
	t.Helper()
	testNativeCommand(t, "systemd-run", "--system", "--quiet", "--collect", "--unit", unit,
		"--uid=axispayload", "--gid=axispayload", fixture, "60")
	t.Cleanup(func() { _ = exec.Command("systemctl", "stop", "--", unit).Run() })
}

func testUnitPID(t *testing.T, unit string) int {
	t.Helper()
	for i := 0; i < 25; i++ {
		fields := testNativeCommand(t, "systemctl", "show", "--property=MainPID", "--value", "--", unit)
		if pid, err := strconv.Atoi(fields); err == nil && pid > 1 {
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("unit %s has no live main PID", unit)
	return 0
}

func testNativeCommand(t *testing.T, command string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), command, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v, %s", command, args, err, out)
	}
	return strings.TrimSpace(string(out))
}
