package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	axisbuildinfo "github.com/toasterbook88/axis/internal/buildinfo"
	"github.com/toasterbook88/axis/internal/daemon"
)

func TestUpdateRejectsUnselectedTargets(t *testing.T) {
	oldGet, oldReplace := updateGetFunc, installReplaceExecutable
	t.Cleanup(func() { updateGetFunc, installReplaceExecutable = oldGet, oldReplace })
	requests, writes := 0, 0
	updateGetFunc = func(string) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected request")
	}
	installReplaceExecutable = func(string, []byte) error { writes++; return errors.New("unexpected replacement") }
	for _, args := range [][]string{{"fleet"}, {"other", "--check"}, {"--path="}, {"--path", ""}, {"--path", " "}, {"--path=", "--all"}, {"--all", "--path", "example"},
		{"--path=", "--path", "other"}, {"--path", "one", "--path", "another"}} {
		cmd := updateCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		requests = 0
		if err := cmd.Execute(); err == nil || requests != 0 || writes != 0 {
			t.Errorf("args %q reached updater: err=%v requests=%d writes=%d", args, err, requests, writes)
		}
	}
}

func TestUpdateManagedDirectoryAlias(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Cellar", "axis", "1.0.0", "bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dest := writeOldBinary(t, dir, "axis")
	link := filepath.Join(root, "bin")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	info, err := inspectAxisInstall(filepath.Join(link, "axis"))
	if err != nil || info.ManagedBy != "homebrew" || !sameFile(info.Resolved, dest) || strings.HasPrefix(info.Resolved, link+"/") {
		t.Fatalf("lost package ownership through directory alias: %+v %v", info, err)
	}
}

func TestUpdateOutwardManagedLink(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Cellar", "axis", "bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	outside := writeOldBinary(t, root, "standalone")
	for _, link := range [][2]string{
		{outside, filepath.Join(dir, "axis")},
		{dir, filepath.Join(root, "tools")},
		{filepath.Join("tools", "axis"), filepath.Join(root, "alias")},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(root, "tools", "axis"), filepath.Join(root, "alias")} {
		info, err := inspectAxisInstall(path)
		if err != nil || info.ManagedBy != "homebrew" || !sameFile(info.Resolved, outside) {
			t.Fatalf("missed intermediate package owner: %+v %v", info, err)
		}
	}
}

func TestUpdateAllKeepsAliasesOfSelf(t *testing.T) {
	home := t.TempDir()
	self := writeOldBinary(t, home, "real")
	alias := filepath.Join(home, axisBinaryName())
	if err := os.Symlink(self, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	targets, err := selectUpdateTargets("", true, self)
	if err != nil || !slices.Contains(targets, alias) || slices.Contains(listKnownInstallPaths(self), alias) {
		t.Fatalf("incorrect update targets or shadows: %v, %v", targets, err)
	}
}

func TestUpdateBatchRequiresAllSelectedPaths(t *testing.T) {
	dir := t.TempDir()
	file := writeOldBinary(t, dir, "axis")
	sibling := writeOldBinary(t, dir, "alternative")
	oldInspect, oldGet := inspectBinary, updateGetFunc
	t.Cleanup(func() { inspectBinary, updateGetFunc = oldInspect, oldGet })
	updateGetFunc = func(string) (*http.Response, error) {
		t.Fatal("downloaded before checking the whole selection")
		return nil, nil
	}
	for _, kind := range []string{"missing", "unverified", "managed alias"} {
		inspectBinary = func(path string) (installInfo, error) {
			info := installInfo{Path: path, Resolved: file, IsAxis: true, Version: "1.0.0", Build: fixtureBuild("1.0.0")}
			if path == sibling {
				switch kind {
				case "missing":
					return installInfo{}, os.ErrNotExist
				case "unverified":
					return inspectAxisInstall(path)
				case "managed alias":
					info.ManagedBy = "homebrew"
				}
			}
			return info, nil
		}
		cmd := updateCmd()
		cmd.SetOut(io.Discard)
		err := installRelease(cmd, &ghRelease{TagName: "v2.0.0"}, "2.0.0", []string{file, sibling}, "", fixtureTags(t, "1.0.0", "2.0.0"), true, io.Discard, io.Discard)
		if (err == nil) != (kind == "managed alias") {
			t.Errorf("batch with %s: %v", kind, err)
		}
	}
}

func TestUpdateSamePrecedenceDifferentRevision(t *testing.T) {
	fixtureCheck(t)
	latest := current() + "+rebuild"
	var out bytes.Buffer
	cmd := updateCmd()
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	tags := fixtureTags(t, current(), latest)
	reportCheck(cmd, tags, resolveSelfPath(), nil, "", latest, 0)
	if strings.Contains(out.String(), "already up to date") || !strings.Contains(out.String(), "latest revision differs") {
		t.Fatalf("equal precedence confused with same build: %s", out.String())
	}
}

func TestUpdateUnknownServicePath(t *testing.T) {
	h := &updateRestartHarness{supervisor: supervisorSystemd}
	h.install(t)
	var out bytes.Buffer
	if err := restartAfterUpdate(context.Background(), "/example.sock", fixtureUpdate(t, writeOldBinary(t, t.TempDir(), "other")), current(), &out); err != nil {
		t.Fatal(err)
	}
	if len(h.calls()) != 0 || !strings.Contains(out.String(), "skipping") {
		t.Fatalf("unknown service executable: calls=%q output=%q", h.calls(), out.String())
	}
}

func TestUpdateLostSupervisorRestriction(t *testing.T) {
	target := writeOldBinary(t, t.TempDir(), "axis")
	h := &updateRestartHarness{}
	h.install(t)
	stubSpawnExecutable(t, target)
	calls := 0
	detectSupervisor = func(context.Context, daemonServiceDependencies) (supervisorType, supervisedService, error) {
		calls++
		if calls == 1 {
			return supervisorNone, supervisedService{}, nil
		}
		return supervisorSystemd, supervisedService{execPath: "/unreplaced/axis", addr: "/other.sock"}, nil
	}
	if err := restartAfterUpdate(context.Background(), "/original.sock", fixtureUpdate(t, target), current(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(h.calls()) != 0 || len(h.addrs()) != 0 {
		t.Fatalf("lost replacement constraints after re-detection: calls=%q polls=%q", h.calls(), h.addrs())
	}
}

func TestUpdateUnobservedTagsDoNotClaimCurrent(t *testing.T) {
	fixtureCheck(t)
	old := updateGetFunc
	t.Cleanup(func() { updateGetFunc = old })
	updateGetFunc = func(url string) (*http.Response, error) {
		if strings.HasSuffix(url, "/releases/latest") {
			data, _ := json.Marshal(ghRelease{TagName: "v" + axisbuildinfo.Version})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
		}
		return nil, errors.New("unobserved")
	}
	cmd := updateCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "already up to date") || !strings.Contains(out.String(), "unverified") {
		t.Fatalf("unsupported current claim: %s", out.String())
	}
}

// Keep archive, installed-file and daemon evidence independent of the
// compiler's test-binary settings and the developer's actual installation.
func fixtureRevision(version string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("example-"+version)))[:40]
}

func fixtureBuild(version string) updateBuild {
	return updateBuild{command: true, moduleVersion: "v" + version, source: axisbuildinfo.Source{
		Revision: fixtureRevision(version), Clean: true, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
	}}
}

func fixtureTags(t *testing.T, installed, latest string) releaseTags {
	t.Helper()
	before := archiveUpdateBuild
	t.Cleanup(func() { archiveUpdateBuild = before })
	archiveUpdateBuild = func([]byte) updateBuild { return fixtureBuild(latest) }
	return releaseTags{installed: fixtureRevision(installed), latest: fixtureRevision(latest), current(): fixtureRevision(current())}
}

func fixtureHealth(t *testing.T) {
	t.Helper()
	before := probeUpdateHealth
	t.Cleanup(func() { probeUpdateHealth = before })
	probeUpdateHealth = func(context.Context, string) (daemonIdentity, error) {
		return daemonIdentity{Version: current(), Commit: fixtureRevision(current()), BuildClean: true}, nil
	}
}

func fixtureUpdate(t *testing.T, path string) installedUpdate {
	t.Helper()
	fixtureHealth(t)
	binary, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	u := newInstalledUpdate(binary, releaseTags{current(): fixtureRevision(current())})
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || !u.record(canonical) {
		t.Fatalf("record test replacement %q: %v", path, err)
	}
	return u
}

func fixtureCheck(t *testing.T) {
	t.Helper()
	(&updateRestartHarness{}).install(t)
	fixtureHealth(t)
	beforeProcess, beforeInspect := processUpdateBuild, inspectBinary
	t.Cleanup(func() { processUpdateBuild, inspectBinary = beforeProcess, beforeInspect })
	processUpdateBuild = func() updateBuild { return fixtureBuild(current()) }
	inspectBinary = func(p string) (installInfo, error) {
		return installInfo{IsAxis: p == resolveSelfPath(), Path: p, Resolved: p, Version: current(), Build: fixtureBuild(current())}, nil
	}
}

func serveFixtureTags(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/tags") {
		return false
	}
	var tags []map[string]any
	for _, v := range []string{current(), "0.8.0", "0.4.0", "99.0.0"} {
		tags = append(tags, map[string]any{"name": "v" + v, "commit": map[string]string{"sha": fixtureRevision(v)}})
	}
	_ = json.NewEncoder(w).Encode(tags)
	return true
}

func TestUpdateTagEvidence(t *testing.T) {
	before := updateGetFunc
	t.Cleanup(func() { updateGetFunc = before })
	tag := fmt.Sprintf(`{"name":"v1.0.0","commit":{"sha":"%s"}}`, fixtureRevision("1.0.0"))
	for _, body := range []string{
		"[" + tag + "]", "[" + tag + "," + tag + "]", "null", "{}", "[]", "[" + tag + "]{}",
		strings.Replace("["+tag+"]", fixtureRevision("1.0.0"), "abcdef0", 1),
		"[" + tag + "]" + strings.Repeat(" ", 1<<20),
		strings.Replace("["+tag+"]", "v1.0.0", "vdevelopment", 1),
		strings.Replace("["+tag+"]", "v1.0.0", "v 1.0.0", 1),
	} {
		updateGetFunc = func(url string) (*http.Response, error) {
			if !strings.HasSuffix(url, "/tags?per_page=100") {
				t.Fatalf("unexpected request %s", url)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		tags, err := fetchReleaseTags()
		if body == "["+tag+"]" {
			if err != nil || tags["1.0.0"] != fixtureRevision("1.0.0") {
				t.Fatalf("clean tag: %v %v", tags, err)
			}
		} else if err == nil || len(tags) > 0 {
			t.Fatalf("accepted invalid tag response (%d bytes)", len(body))
		}
	}
}

func TestUpdateSameVersionDivergence(t *testing.T) {
	fixtureCheck(t)
	dir := t.TempDir()
	extra := writeOldBinary(t, dir, "extra")
	const daemonPath = "/example/other.sock"
	detectSupervisor = func(context.Context, daemonServiceDependencies) (supervisorType, supervisedService, error) {
		return supervisorSystemd, supervisedService{execPath: extra, addr: daemonPath}, nil
	}
	process := fixtureBuild(current())
	process.source.Revision = fixtureRevision("development")
	other := fixtureBuild(current())
	other.source.Revision = fixtureRevision("experimental")
	processUpdateBuild = func() updateBuild { return process }
	inspectBinary = func(p string) (installInfo, error) {
		info := installInfo{Path: p, Resolved: p, Version: current(), IsAxis: true}
		switch p {
		case resolveSelfPath():
			info.Build = process
		case extra:
			info.Build = other
		default:
			info.IsAxis = false
		}
		return info, nil
	}
	probeUpdateHealth = func(ctx context.Context, addr string) (daemonIdentity, error) {
		if _, ok := ctx.Deadline(); !ok || addr != daemonPath {
			t.Fatalf("wrong daemon probe %q", addr)
		}
		return daemonIdentity{Version: current(), Commit: other.source.Revision[:9]}, nil
	}
	previousGet := updateGetFunc
	t.Cleanup(func() { updateGetFunc = previousGet })
	requests := 0
	updateGetFunc = func(url string) (*http.Response, error) {
		requests++
		var data string
		switch {
		case strings.HasSuffix(url, "/releases/latest"):
			data = fmt.Sprintf(`{"tag_name":"v%s"}`, current())
		case strings.HasSuffix(url, "/tags?per_page=100"):
			data = fmt.Sprintf(`[{"name":"v%s","commit":{"sha":"%s"}}]`, current(), fixtureRevision(current()))
		default:
			t.Fatalf("unexpected request %s", url)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	}
	cmd := updateCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--check", "--path", extra})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{resolveSelfPath(), process.source.Revision, extra, other.source.Revision, "Daemon: v" + current() + " commit " + other.source.Revision[:9], "daemon revision differs", "revision differs from release tag", "Target (protected", "automatic restart disabled"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %s", want, out.String())
		}
	}
	if requests != 2 || strings.Contains(out.String(), "up to date") || strings.Contains(out.String(), "Run `axis update") {
		t.Fatalf("unsafe advice or extra requests (%d): %s", requests, out.String())
	}
}

func TestUpdateRefusesUnverifiedTargetsBeforeDownload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*installInfo)
	}{
		{"divergent", func(info *installInfo) { info.Build.source.Revision = fixtureRevision("other") }},
		{"missing", func(info *installInfo) { info.Build.source = axisbuildinfo.Source{} }},
		{"dirty", func(info *installInfo) { info.Build.source.Dirty = true; info.Build.source.Clean = false }},
		{"different command", func(info *installInfo) { info.Build.command = false }},
		{"foreign architecture", func(info *installInfo) { info.Build.source.GOARCH = "other" }},
		{"foreign operating system", func(info *installInfo) { info.Build.source.GOOS = "other" }},
		{"invalid version", func(info *installInfo) { info.Version = "local" }},
		{"other module version", func(info *installInfo) { info.Build.moduleVersion = "v1.0.1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldInspect, oldGet, oldWrite := inspectBinary, updateGetFunc, installReplaceExecutable
			t.Cleanup(func() { inspectBinary, updateGetFunc, installReplaceExecutable = oldInspect, oldGet, oldWrite })
			good := writeOldBinary(t, t.TempDir(), "one")
			bad := writeOldBinary(t, t.TempDir(), "two")
			inspectBinary = func(p string) (installInfo, error) {
				info := installInfo{IsAxis: true, Path: p, Resolved: p, Version: "1.0.0", Build: fixtureBuild("1.0.0")}
				if p == bad {
					tc.change(&info)
				}
				return info, nil
			}
			updateGetFunc = func(string) (*http.Response, error) { t.Fatal("fetched archive"); return nil, nil }
			installReplaceExecutable = func(string, []byte) error { t.Fatal("replaced file"); return nil }
			for _, targets := range [][]string{{bad}, {good, bad}, {bad, good}} {
				err := installRelease(updateCmd(), &ghRelease{TagName: "v2.0.0"}, "2.0.0", targets, "", fixtureTags(t, "1.0.0", "2.0.0"), false, io.Discard, io.Discard)
				if err == nil || !strings.Contains(err.Error(), "refusing update") {
					t.Fatalf("targets=%q error=%v", targets, err)
				}
			}
		})
	}
}

func TestUpdateRechecksWholeBatchAndArchive(t *testing.T) {
	for _, tc := range []string{"source changed", "link moved", "file replaced", "in place", "wrong release", "wrong platform", "not a Go executable", "right release"} {
		t.Run(tc, func(t *testing.T) {
			prevInspect, prevArchive, prevWrite := inspectBinary, archiveUpdateBuild, installReplaceExecutable
			t.Cleanup(func() {
				inspectBinary, archiveUpdateBuild, installReplaceExecutable = prevInspect, prevArchive, prevWrite
			})
			first := writeOldBinary(t, t.TempDir(), "first")
			last := writeOldBinary(t, t.TempDir(), "last")
			seen, writes := 0, 0
			inspectBinary = func(p string) (installInfo, error) {
				info := installInfo{IsAxis: true, Path: p, Resolved: p, Version: "1.0.0", Build: fixtureBuild("1.0.0")}
				if p == last {
					seen++
					if seen > 1 {
						switch tc {
						case "source changed":
							info.Build.source.Revision = fixtureRevision("other")
						case "link moved":
							info.Resolved = first
						}
					}
				}
				return info, nil
			}
			installReplaceExecutable = func(string, []byte) error { writes++; return nil }
			tags := fixtureTags(t, "1.0.0", "2.0.0")
			archiveUpdateBuild = func(data []byte) updateBuild {
				b := fixtureBuild("2.0.0")
				switch tc {
				case "in place":
					rewriteKeepingFileInfo(t, last)
				case "file replaced":
					if err := os.Rename(writeOldBinary(t, filepath.Dir(last), "new"), last); err != nil {
						t.Fatal(err)
					}
				case "wrong release":
					b.source.Revision = fixtureRevision("other")
				case "wrong platform":
					b.source.GOARCH = "other"
				case "not a Go executable":
					return prevArchive(data)
				}
				return b
			}
			withReleaseServer(t, "2.0.0", []byte("fixture"), func() {
				rel, err := fetchLatestRelease()
				if err != nil {
					t.Fatal(err)
				}
				cmd := updateCmd()
				cmd.SetOut(io.Discard)
				err = installRelease(cmd, rel, "2.0.0", []string{first, last}, "", tags, true, io.Discard, io.Discard)
				if tc == "right release" {
					if err != nil || writes != 2 || seen != 2 {
						t.Fatalf("verified batch: %v writes=%d seen=%d", err, writes, seen)
					}
				} else if err == nil || writes != 0 {
					t.Fatalf("rejected batch: %v writes=%d", err, writes)
				}
			})
		})
	}
}

func TestUpdatePhysicalInstallLocation(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Cellar", "distribution", "bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dest := writeOldBinary(t, dir, axisBinaryName())
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	t.Chdir(alias)
	t.Setenv("PWD", alias)
	info, err := inspectAxisInstall(axisBinaryName())
	if err != nil || info.ManagedBy != "homebrew" || info.Resolved != dest {
		t.Errorf("missed managed target in logical directory: %+v %v", info, err)
	}
	// An early Clean on this PATH entry silently selects a different file.
	nested := filepath.Join(root, "tools")
	if err := os.Mkdir(filepath.Join(dir, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "child"), nested); err != nil {
		t.Fatal(err)
	}
	other := writeOldBinary(t, root, axisBinaryName())
	t.Setenv("PATH", nested+"/..")
	for _, p := range listKnownInstallPaths("") {
		if sameFile(other, p) {
			t.Errorf("selected wrong file %s", p)
		}
		if sameFile(dest, p) {
			return
		}
	}
	t.Fatalf("physical target missing: %v", listKnownInstallPaths(""))
}

func TestUpdateInvalidSingleTarget(t *testing.T) {
	tags := fixtureTags(t, current(), "2.0.0")
	for _, name := range []string{"missing", "unrelated"} {
		p := filepath.Join(t.TempDir(), name)
		if name == "unrelated" {
			writeOldBinary(t, filepath.Dir(p), name)
		}
		err := installRelease(updateCmd(), &ghRelease{TagName: "v2.0.0"}, "2.0.0", []string{p}, "", tags, true, io.Discard, io.Discard)
		if err == nil {
			t.Errorf("reported success for %s", name)
		}
	}
}

func TestUpdateSupervisorChangeDuringProbe(t *testing.T) {
	for _, change := range []string{"address", "executable", "manager"} {
		t.Run(change, func(t *testing.T) {
			target := writeOldBinary(t, t.TempDir(), "axis")
			h := &updateRestartHarness{supervisor: supervisorSystemd, service: supervisedService{execPath: target, addr: "/service.sock"}}
			h.install(t)
			u := fixtureUpdate(t, target)
			called := false
			healthy := probeUpdateHealth
			probeUpdateHealth = func(ctx context.Context, addr string) (daemonIdentity, error) {
				called = true
				if addr != h.service.addr {
					t.Fatalf("unexpected address %q", addr)
				}
				switch change {
				case "address":
					h.service.addr = "/new.sock"
				case "executable":
					h.service.execPath = "/other/axis"
				case "manager":
					h.supervisor = supervisorLaunchd
				}
				return healthy(ctx, addr)
			}
			if err := restartAfterUpdate(t.Context(), "/default.sock", u, current(), io.Discard); err != nil {
				t.Fatal(err)
			}
			if !called || len(h.calls()) != 0 || len(h.addrs()) != 0 {
				t.Fatalf("called=%v restarts=%v polls=%v", called, h.calls(), h.addrs())
			}
		})
	}
}

func TestUpdateDaemonProofRequiredForRestart(t *testing.T) {
	for _, reason := range []string{"older daemon", "unreachable", "dirty", "mismatch", "absent version"} {
		t.Run(reason, func(t *testing.T) {
			target := writeOldBinary(t, t.TempDir(), "axis")
			h := &updateRestartHarness{supervisor: supervisorSystemd, service: supervisedService{execPath: target, addr: "/service.sock"}}
			h.install(t)
			probeUpdateHealth = func(ctx context.Context, addr string) (daemonIdentity, error) {
				if _, ok := ctx.Deadline(); !ok || addr != "/service.sock" {
					t.Fatalf("bad probe: %s", addr)
				}
				id := daemonIdentity{Version: current(), Commit: fixtureRevision(current()), BuildClean: true}
				switch reason {
				case "older daemon":
					id.BuildClean = false
				case "unreachable":
					return daemonIdentity{}, errors.New("health unavailable")
				case "dirty":
					id.Commit += "-dirty"
				case "mismatch":
					id.Commit = fixtureRevision("other")
				case "absent version":
					id.Version = ""
				}
				return id, nil
			}
			out, _, err := runInstallRelease(t, []string{target}, "1.0.0", "2.0.0", false)
			b, readErr := os.ReadFile(target)
			if err != nil || readErr != nil || string(b) != "NEW-BINARY-2.0.0" || len(h.calls()) != 0 || len(h.addrs()) != 0 || !strings.Contains(out, "skipping automatic restart") {
				t.Fatalf("write=%q err=%v %v calls=%q output=%s", b, err, readErr, h.calls(), out)
			}
		})
	}
}

func TestUpdateHealthStaysAtService(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed service redirect")
		fmt.Fprint(w, `{"version":"1.0.0","commit":"abcdef0","build_clean":true}`)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if _, err := probeUpdateHealth(t.Context(), srv.URL); err == nil {
		t.Error("accepted redirected health")
	}
}

func TestUpdateUnderSudoChecksServiceDuringInspectionAndRestart(t *testing.T) {
	target := writeOldBinary(t, t.TempDir(), "axis")
	for _, execPath := range []string{"", "relative", target} {
		t.Run("exec-"+filepath.Base(execPath), func(t *testing.T) {
			home := t.TempDir()
			writeManagedUnit(t, home, execPath+" daemon start --addr /custom.sock")
			h := &sudoRestartHarness{goos: "linux", inv: sudoInvoker{name: "op", uid: 1000, home: home}}
			h.install(t)
			u := fixtureUpdate(t, target)
			base := probeUpdateHealth
			count := 0
			probeUpdateHealth = func(ctx context.Context, addr string) (daemonIdentity, error) {
				if addr != "/custom.sock" {
					t.Fatalf("wrong invoker service: %q", addr)
				}
				count++
				return base(ctx, addr)
			}
			var out bytes.Buffer
			reportUpdateDaemon(t.Context(), &out, u.tags, fixtureBuild(current()))
			if execPath != "" && (!strings.Contains(out.String(), "Daemon: v"+current()) || count != 1) {
				t.Fatalf("inspection: %s", out.String())
			}
			if err := restartAfterUpdate(t.Context(), "/default.sock", u, current(), &out); err != nil {
				t.Fatal(err)
			}
			want := filepath.IsAbs(execPath)
			restarted := strings.Contains(strings.Join(h.calls, "\n"), " restart ")
			if restarted != want || (count == 2) != want || h.spawns != 0 {
				t.Fatalf("health=%d calls=%v spawns=%d want restart=%v", count, h.calls, h.spawns, want)
			}
		})
	}
}

func TestUpdateCLIProtectsChangedProcess(t *testing.T) {
	fixtureCheck(t)
	b := fixtureBuild(current())
	b.source.Revision = fixtureRevision("different source")
	processUpdateBuild = func() updateBuild { return b }
	oldGet, oldWrite := updateGetFunc, installReplaceExecutable
	t.Cleanup(func() { updateGetFunc, installReplaceExecutable = oldGet, oldWrite })
	installReplaceExecutable = func(string, []byte) error { t.Fatal("attempted write"); return nil }
	self := resolveSelfPath()
	for _, args := range [][]string{{}, {"--all"}, {"--path", self}, {"--check"}} {
		requests := 0
		updateGetFunc = func(url string) (*http.Response, error) {
			requests++
			w := httptest.NewRecorder()
			switch {
			case strings.HasSuffix(url, "/releases/latest"):
				fmt.Fprint(w, `{"tag_name":"v99.0.0"}`)
			case strings.HasSuffix(url, "/tags?per_page=100"):
				serveFixtureTags(w, httptest.NewRequest("GET", "/tags", nil))
			default:
				t.Fatal("unexpected download")
			}
			return w.Result(), nil
		}
		cmd := updateCmd()
		var out bytes.Buffer
		cmd.SetArgs(args)
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.Execute()
		if requests != 2 {
			t.Fatalf("%v: made %d requests", args, requests)
		}
		if len(args) > 0 && args[0] == "--check" {
			if err != nil || !strings.Contains(out.String(), "File at running path differs") || strings.Contains(out.String(), "Run `axis update") {
				t.Fatalf("inspection: %s %v", out.String(), err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "running build") {
			t.Errorf("unprotected process, args=%v err=%v", args, err)
		}
	}
}

func TestUpdateOfflineStillReportsLocalEvidence(t *testing.T) {
	fixtureCheck(t)
	oldGet := updateGetFunc
	t.Cleanup(func() { updateGetFunc = oldGet })
	updateGetFunc = func(string) (*http.Response, error) { return nil, errors.New("offline") }
	cmd := updateCmd()
	var out bytes.Buffer
	cmd.SetArgs([]string{"--check"})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.Execute()
	if err == nil || !strings.Contains(out.String(), fixtureRevision(current())) || !strings.Contains(out.String(), "Daemon:") || strings.Contains(out.String(), "up to date") {
		t.Fatalf("no local evidence: %s %v", out.String(), err)
	}
}

func TestUpdateAmbiguousHealth(t *testing.T) {
	for _, data := range []string{
		`{"build_clean":false,"BUILD_CLEAN":true}`, `{"version":"one","version":"two"}`, `{}{}`,
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, data) }))
		if _, err := probeUpdateHealth(t.Context(), s.URL); err == nil {
			t.Errorf("accepted ambiguous health: %s", data)
		}
		s.Close()
	}
}

func TestUpdateDisplayStampNeverAuthorizesWrite(t *testing.T) {
	version := current()
	tags := releaseTags{version: fixtureRevision(version)}
	b := fixtureBuild(version)
	b.source = axisbuildinfo.Source{}
	for _, stamp := range []string{tags[version][:7], tags[version], tags[version] + "-dirty"} {
		observed := runningBuild(b, stamp)
		if observed.display() != stamp || observed.differs(tags[version]) || !observed.differs(fixtureRevision("other")) ||
			observed.refusal(version, tags) == "" || observed.source.Revision != "" {
			t.Errorf("confused display stamp and build evidence: %+v", observed)
		}
	}
	if strings.Contains(updateField("status\nextra"), "\n") {
		t.Fatal("displayed raw terminal control")
	}
}

func TestUpdateServiceAddressMatchesDaemonFlags(t *testing.T) {
	for _, flags := range [][]string{{"--addr=/custom.sock"}, {"--addr", "/first.sock", "--addr", "/custom.sock"},
		{"--addr", "/custom.sock", "--no-color"}, {"--addr", "/custom.sock", "--cache-addr", "/cache.sock"}} {
		svc := serviceFromArgs(append([]string{"/opt/axis", "daemon", "start"}, flags...))
		if svc.addr != "/custom.sock" {
			t.Errorf("address for %q = %q", flags, svc.addr)
		}
	}
	for _, flags := range [][]string{{"--addr"}, {"--addr="}, {"--bogus", "/example.sock"}} {
		svc := serviceFromArgs(append([]string{"/opt/axis", "daemon", "start"}, flags...))
		if svc.execPath != "" {
			t.Errorf("malformed service accepted: %q", flags)
		}
	}
}

func TestUpdateMissingSupervisorEvidence(t *testing.T) {
	dir := t.TempDir()
	target := writeOldBinary(t, dir, "axis")
	stubSpawnExecutable(t, target)
	writeManagedUnit(t, dir, target+" daemon start --addr /service.sock")
	rh := &restartHarness{metas: []daemon.Metadata{{Version: "0.1.0", Ready: true}, serving()}, pid: 111}
	rh.install(t)
	deps := daemonServiceDependencies{goos: "linux", homeDir: func() (string, error) { return dir, nil }, run: func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("manager unavailable")
	}}
	var out bytes.Buffer
	err := restartSupervisedDaemon(t.Context(), deps, "/service.sock", fixtureUpdate(t, target), current(), &out)
	if err != nil || rh.terminates != 0 || rh.spawns != 0 || !strings.Contains(out.String(), "skipping") {
		t.Fatalf("err=%v terminated=%d spawned=%d output=%s", err, rh.terminates, rh.spawns, out.String())
	}
}

func rewriteKeepingFileInfo(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), int(fi.Size())), fi.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateReplacedFileMovesDuringHealth(t *testing.T) {
	for _, supervisor := range []supervisorType{supervisorSystemd, supervisorNone} {
		for _, kind := range []string{"link", "other file", "in place"} {
			t.Run(fmt.Sprintf("%d/%s", supervisor, kind), func(t *testing.T) {
				dir := t.TempDir()
				target := writeOldBinary(t, dir, "axis")
				other := writeOldBinary(t, dir, "other")
				h := &updateRestartHarness{supervisor: supervisor, service: supervisedService{execPath: target, addr: "/service.sock"}, daemonVersion: "2.0.0"}
				h.install(t)
				stubSpawnExecutable(t, target)
				rh := &restartHarness{metas: []daemon.Metadata{{Version: "1.0.0", Ready: true}, {Version: "2.0.0", Ready: true}}, pid: 111}
				rh.install(t)
				healthy := probeUpdateHealth
				moved := false
				probeUpdateHealth = func(ctx context.Context, addr string) (daemonIdentity, error) {
					if !moved && kind == "in place" {
						rewriteKeepingFileInfo(t, target)
						moved = true
					}
					if !moved {
						if err := os.Rename(target, target+".saved"); err != nil {
							t.Fatal(err)
						}
						move := os.Rename
						if kind == "link" {
							move = os.Symlink
						}
						if err := move(other, target); err != nil {
							t.Fatal(err)
						}
						moved = true
					}
					return healthy(ctx, addr)
				}
				out, _, err := runInstallRelease(t, []string{target}, "1.0.0", "2.0.0", false)
				if err != nil || !moved || len(h.calls()) != 0 || rh.terminates != 0 || rh.spawns != 0 || !strings.Contains(out, "skipping") {
					t.Fatalf("err=%v moved=%t calls=%v terminations=%d spawns=%d output=%s", err, moved, h.calls(), rh.terminates, rh.spawns, out)
				}
			})
		}
	}
}

func TestUpdateBadReleaseStillReportsLocalEvidence(t *testing.T) {
	fixtureCheck(t)
	before := updateGetFunc
	t.Cleanup(func() { updateGetFunc = before })
	updateGetFunc = func(string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"tag_name":"vbroken"}`))}, nil
	}
	cmd := updateCmd()
	other := filepath.Join(t.TempDir(), "other")
	var out bytes.Buffer
	cmd.SetArgs([]string{"--check", "--path", other})
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	if err == nil || !strings.Contains(out.String(), fixtureRevision(current())) || !strings.Contains(out.String(), "Daemon:") || !strings.Contains(out.String(), other) {
		t.Errorf("local evidence missing: %v %s", err, out.String())
	}
}

func fixtureLoadedService(t *testing.T, goos, home string) []byte {
	t.Helper()
	path, err := daemonServicePath(goos, home)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return []byte("LoadState=not-found\nActiveState=inactive\nNeedDaemonReload=no\nDropInPaths=\nExecStart=\nFragmentPath=\nMainPID=0\n")
	}
	if err != nil {
		t.Fatal(err)
	}
	if goos == "darwin" {
		args := launchdProgramArguments(string(b))
		return fmt.Appendf(nil, "state = running\npid = 111\npath = %s\nprogram = %s\narguments = {\n%s\n}\n", path, args[0], strings.Join(args, "\n"))
	}
	args := systemdExecStartArgs(string(b))
	return fmt.Appendf(nil, "LoadState=loaded\nActiveState=active\nMainPID=111\nNeedDaemonReload=no\nFragmentPath=%s\nDropInPaths=\nExecStart={ path=%s ; argv[]=%s ; ignore_errors=no ; }\n", path, args[0], strings.Join(args, " "))
}

func TestUpdateRequiresLoadedCommand(t *testing.T) {
	home := t.TempDir()
	exe := writeOldBinary(t, home, "axis")
	writeManagedUnit(t, home, exe+" daemon start --addr=/custom.sock")
	status := string(fixtureLoadedService(t, "linux", home))
	for _, sub := range [][2]string{{"NeedDaemonReload=no", "NeedDaemonReload=yes"}, {"DropInPaths=", "DropInPaths=/override.conf"}, {"FragmentPath=", "FragmentPath=/wrong"}, {"/custom.sock", "/wrong.sock"}, {"ActiveState=active", "ActiveState=inactive"}} {
		deps := daemonServiceDependencies{goos: "linux", homeDir: func() (string, error) { return home, nil }, run: func(context.Context, string, ...string) ([]byte, error) {
			return []byte(strings.ReplaceAll(status, sub[0], sub[1])), nil
		}}
		u := fixtureUpdate(t, exe)
		probeUpdateHealth = func(context.Context, string) (daemonIdentity, error) {
			t.Fatal("used health for a different service")
			return daemonIdentity{}, nil
		}
		var out bytes.Buffer
		if err := restartSupervisedDaemon(t.Context(), deps, "/default.sock", u, current(), &out); err != nil || !strings.Contains(out.String(), "skipping") {
			t.Fatalf("could not prove loaded command for %v: %s %v", sub, out.String(), err)
		}
	}
	args := []string{exe, "daemon", "start", "--addr", "/custom.sock"}
	path := "/example.plist"
	text := "state = running\npid = 111\npath = " + path + "\nprogram = " + exe + "\narguments = {\n" + strings.Join(args, "\n") + "\n}\n"
	if loadedAgentPID(text, "", path, args) != 111 {
		t.Fatal("loaded agent identity missing")
	}
	for _, reply := range []string{strings.Replace(text, "custom", "different", 1), text + text, ""} {
		if loadedAgentPID(reply, "", path, args) != 0 {
			t.Fatal("accepted different or ambiguous job")
		}
	}
}

func TestUpdateRequiresRawReleaseVersion(t *testing.T) {
	before := updateGetFunc
	t.Cleanup(func() { updateGetFunc = before })
	for _, tag := range []string{"vdevelopment", "v 1.2.3", "v1.2.3 ", "vv1.2.3", "v1.02.3", "v1.2.3\t"} {
		version := strings.TrimPrefix(tag, "v")
		tags := releaseTags{version: fixtureRevision(version)}
		if tags.daemonReason(daemonIdentity{Version: version, Commit: tags[version], BuildClean: true}) == "" {
			t.Errorf("daemon accepted %q", tag)
		}
		updateGetFunc = func(string) (*http.Response, error) {
			body, _ := json.Marshal(ghRelease{TagName: tag})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
		}
		if _, err := fetchLatestRelease(); err == nil {
			t.Errorf("latest release accepted %q", tag)
		}
	}
}

func TestUpdateShadowCountIgnoresDirectoryAliases(t *testing.T) {
	fixtureCheck(t)
	dir := t.TempDir()
	file := writeOldBinary(t, dir, "axis")
	link := filepath.Join(t.TempDir(), "bin")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	const previous = "0.1.0"
	original := inspectBinary
	inspectBinary = func(p string) (installInfo, error) {
		if sameFile(p, file) {
			return installInfo{IsAxis: true, Path: p, Resolved: file, Version: previous, Build: fixtureBuild(previous)}, nil
		}
		return original(p)
	}
	cmd := updateCmd()
	cmd.SetContext(t.Context())
	var out bytes.Buffer
	cmd.SetOut(&out)
	alias := filepath.Join(link, "axis")
	reportCheck(cmd, fixtureTags(t, previous, current()), resolveSelfPath(), []string{file, alias}, "", current(), 0)
	for _, want := range []string{"refresh 1 stale", file, alias} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %s: %s", want, out.String())
		}
	}
}

func TestUpdateDaemonHealthRequiresFullRelease(t *testing.T) {
	prefix := "abcdef0"
	one, two := prefix+strings.Repeat("a", 33), prefix+strings.Repeat("b", 33)
	tags := releaseTags{"1.0.0": one, "1.1.0": two}
	for _, commit := range []string{prefix, one[:10], two, one + "-dirty", one} {
		id := daemonIdentity{Version: "1.0.0", Commit: commit, BuildClean: true}
		if (tags.daemonReason(id) == "") != (commit == one) {
			t.Errorf("wrong decision for %q", commit)
		}
	}
}

func TestUpdateRechecksEverySelectedAlias(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved=%v", change), func(t *testing.T) {
			root := t.TempDir()
			target, other := writeOldBinary(t, root, "axis"), writeOldBinary(t, root, "other")
			link := filepath.Join(root, "link")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			original, write := inspectBinary, installReplaceExecutable
			t.Cleanup(func() { inspectBinary, installReplaceExecutable = original, write })
			aliases, writes := 0, 0
			inspectBinary = func(path string) (installInfo, error) {
				if path == link {
					aliases++
				}
				resolved, err := filepath.EvalSymlinks(path)
				return installInfo{Path: path, Resolved: resolved, IsAxis: true, IsSymlink: path != resolved, Version: "1.0.0", Build: fixtureBuild("1.0.0")}, err
			}
			installReplaceExecutable = func(path string, _ []byte) error {
				if path != target {
					t.Fatal("incorrect replacement destination")
				}
				writes++
				return nil
			}
			tags := fixtureTags(t, "1.0.0", "2.0.0")
			archiveUpdateBuild = func([]byte) updateBuild {
				if change {
					if err := os.Rename(link, link+".saved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(other, link); err != nil {
						t.Fatal(err)
					}
				}
				return fixtureBuild("2.0.0")
			}
			withReleaseServer(t, "2.0.0", []byte("fixture"), func() {
				rel, err := fetchLatestRelease()
				if err != nil {
					t.Fatal(err)
				}
				cmd := updateCmd()
				cmd.SetOut(io.Discard)
				err = installRelease(cmd, rel, "2.0.0", []string{target, link}, "", tags, true, io.Discard, io.Discard)
				if aliases != 2 || change && (writes != 0 || err == nil) || !change && (writes != 1 || err != nil) {
					t.Fatalf("alias checks=%d writes=%d err=%v", aliases, writes, err)
				}
			})
		})
	}
}

func TestUpdateManagedFileWithoutBuildMetadata(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Cellar")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	target := writeOldBinary(t, dir, "axis")
	(&updateRestartHarness{}).install(t)
	var self bytes.Buffer
	cmd := updateCmd()
	cmd.SetContext(t.Context())
	cmd.SetOut(&self)
	reportCheck(cmd, fixtureTags(t, current(), current()), target, nil, "", current(), 0)
	if !strings.Contains(self.String(), "Managed by:      homebrew") || !strings.Contains(self.String(), "unverified file at running path") {
		t.Errorf("missing running file ownership: %s", self.String())
	}
	for _, explicit := range []string{"", target} {
		var out bytes.Buffer
		cmd := updateCmd()
		cmd.SetContext(t.Context())
		cmd.SetOut(&out)
		reportCheck(cmd, fixtureTags(t, current(), current()), resolveSelfPath(), []string{target}, explicit, current(), 0)
		if !strings.Contains(out.String(), "managed/homebrew") || !strings.Contains(out.String(), "unverified AXIS file") {
			t.Errorf("missing package information: %s", out.String())
		}
	}
}
