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
	"strings"
	"testing"

	axisbuildinfo "github.com/toasterbook88/axis/internal/buildinfo"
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
	for _, args := range [][]string{{"fleet"}, {"other", "--check"}, {"--path="}, {"--path", ""}, {"--path", " "}, {"--path=", "--all"}, {"--all", "--path", "example"}} {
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

func TestUpdateUnknownServicePath(t *testing.T) {
	h := &updateRestartHarness{supervisor: supervisorSystemd}
	h.install(t)
	var out bytes.Buffer
	if err := restartAfterUpdate(context.Background(), "/example.sock", fixtureUpdate(t, "/unrelated/axis"), current(), &out); err != nil {
		t.Fatal(err)
	}
	if len(h.calls()) != 0 || !strings.Contains(out.String(), "skipping") {
		t.Fatalf("unknown service executable: calls=%q output=%q", h.calls(), out.String())
	}
}

func TestUpdateLostSupervisorRestriction(t *testing.T) {
	h := &updateRestartHarness{}
	h.install(t)
	calls := 0
	detectSupervisor = func(context.Context, daemonServiceDependencies) (supervisorType, supervisedService, error) {
		calls++
		if calls == 1 {
			return supervisorNone, supervisedService{}, nil
		}
		return supervisorSystemd, supervisedService{execPath: "/unreplaced/axis", addr: "/other.sock"}, nil
	}
	if err := restartAfterUpdate(context.Background(), "/original.sock", fixtureUpdate(t, "/usr/local/bin/axis"), current(), io.Discard); err != nil {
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
		return daemonIdentity{Version: current(), Commit: fixtureRevision(current())[:7], BuildClean: true}, nil
	}
}

func fixtureUpdate(t *testing.T, path string) installedUpdate {
	t.Helper()
	fixtureHealth(t)
	return installedUpdate{paths: []string{path}, tags: releaseTags{current(): fixtureRevision(current())}}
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
	for _, tc := range []string{"source changed", "link moved", "file replaced", "wrong release", "wrong platform", "not a Go executable", "right release"} {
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
				id := daemonIdentity{Version: current(), Commit: fixtureRevision(current())[:7], BuildClean: true}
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
	for _, execPath := range []string{"", "relative", "/sample/axis"} {
		t.Run("exec-"+filepath.Base(execPath), func(t *testing.T) {
			home := t.TempDir()
			writeManagedUnit(t, home, execPath+" daemon start --addr /custom.sock")
			h := &sudoRestartHarness{goos: "linux", inv: sudoInvoker{name: "op", uid: 1000, home: home}}
			h.install(t)
			u := fixtureUpdate(t, "/sample/axis")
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
			if !strings.Contains(out.String(), "Daemon: v"+current()) || count != 1 {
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
