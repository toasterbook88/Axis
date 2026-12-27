package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
)

func fixtureDaemon(version string) daemonIdentity {
	return daemonIdentity{StartedAt: time.Unix(4242, 0), Version: version, Commit: fixtureRevision(version), BuildClean: true, RestartReady: true, CacheReady: true}
}

func fixtureMetadata(version string, pid int, exe string) daemon.Metadata {
	return daemon.Metadata{
		Version: version, Commit: fixtureRevision(version)[:9], PID: pid, Executable: exe,
		StartedAt: time.Unix(int64(pid), 0), Ready: true,
	}
}

// No operating system process lookup, signals or spawning in these tests.
type standaloneUpdateFixture struct {
	metadata                          daemon.Metadata
	health                            daemonIdentity
	owner                             int
	standalone                        bool
	probes, reads, terminates, spawns int
	onProbe, onRead, onStop, onSpawn  func()
	stopErr                           error
}

func stubStandaloneUpdate(t *testing.T, target, before, want string) (*standaloneUpdateFixture, installedUpdate) {
	t.Helper()
	stubSpawnExecutable(t, target)
	u := fixtureUpdate(t, target)
	u.tags = fixtureTags(t, before, want)
	s := &standaloneUpdateFixture{
		metadata: fixtureMetadata(before, 111, target), health: fixtureDaemon(before),
		owner: 111, standalone: true,
	}
	s.health.StartedAt = s.metadata.StartedAt
	prevDeps, prevHealth, prevGrace := restartServiceDeps, restartFetchHealth, restartGraceWindow
	t.Cleanup(func() { restartServiceDeps, restartFetchHealth, restartGraceWindow = prevDeps, prevHealth, prevGrace })
	restartGraceWindow = 15 * time.Millisecond
	probeUpdateHealth = func(context.Context, string) (daemonIdentity, error) {
		s.probes++
		if s.onProbe != nil {
			s.onProbe()
		}
		return s.health, nil
	}
	restartFetchHealth = func(context.Context, string) (daemonIdentity, error) { return s.health, nil }
	restartServiceDeps = func() daemonServiceDependencies {
		d := prevDeps()
		d.process = updateProcesses{
			listener:   func(context.Context, string) (int, error) { return s.owner, nil },
			standalone: func(pid int) bool { return pid == s.owner && s.standalone },
			metadata: func(context.Context, string) (daemon.Metadata, error) {
				s.reads++
				if s.onRead != nil {
					s.onRead()
				}
				return s.metadata, nil
			},
			prepareStop: func(pid int) (func(context.Context) error, func(), error) {
				return func(context.Context) error {
					if pid != s.owner || pid != 111 {
						t.Fatalf("wrong process %d", pid)
					}
					s.terminates++
					s.owner = 0
					if s.onStop != nil {
						s.onStop()
					}
					return s.stopErr
				}, func() {}, nil
			},
			spawn: func(exe, addr string) (int, error) {
				resolved, err := filepath.EvalSymlinks(target)
				if err != nil || exe != resolved || s.owner != 0 || addr != "127.0.0.1:1" {
					t.Fatalf("unexpected spawn %q %q owner %d", exe, addr, s.owner)
				}
				s.spawns++
				s.owner = 4242
				s.metadata = fixtureMetadata(want, s.owner, exe)
				s.health = fixtureDaemon(want)
				if s.onSpawn != nil {
					s.onSpawn()
				}
				return 4242, nil
			},
		}
		return d
	}
	return s, u
}

// Closing the old listener does not close its accepted connections.
func TestUpdateHealthFollowsListenerHandoff(t *testing.T) {
	serve := func(addr, version string) net.Listener {
		l, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "{\"version\":\""+version+"\"}")
		})}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
		return l
	}
	first := serve("127.0.0.1:0", "1.0.0")
	addr := first.Addr().String()
	if id, err := versionQueryDaemon(t.Context(), addr); err != nil || id.Version != "1.0.0" {
		t.Fatalf("old listener: %+v, %v", id, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	serve(addr, "2.0.0")
	if id, err := versionQueryDaemon(t.Context(), addr); err != nil || id.Version != "2.0.0" {
		t.Fatalf("new listener: %+v, %v", id, err)
	}
}

func TestUpdateUsesHealthTimePrecision(t *testing.T) {
	path := writeOldBinary(t, t.TempDir(), "axis")
	u := fixtureUpdate(t, path)
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	r := updateRestart{installedUpdate: u, physical: physical}
	meta, id := fixtureMetadata(current(), 4242, path), fixtureDaemon(current())
	meta.StartedAt = meta.StartedAt.Add(950 * time.Millisecond)
	if !r.matches(meta, id, 4242) {
		t.Fatal("metadata and health agree to the reported second")
	}
}

func TestUpdateManualRestartRejectsUnknownServiceFlags(t *testing.T) {
	home := t.TempDir()
	writeManagedUnit(t, home, "/opt/axis daemon start --addr /custom.sock --bad-flag")
	deps := daemonServiceDependencies{
		goos: "linux", homeDir: func() (string, error) { return home, nil },
		run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "restart") {
				t.Fatal("restarted a service with an unknown address")
			}
			return nil, nil
		},
	}
	if err := restartSupervisedDaemon(t.Context(), deps, "/default.sock", installedUpdate{}, current(), io.Discard); err == nil {
		t.Fatal("accepted an invalid managed command")
	}
}

func TestUpdateStandalonePreconditions(t *testing.T) {
	for _, change := range []string{"PID", "lost owner", "foreign service", "commit", "dirty", "missing commit", "ambiguous prefix", "metadata version", "other file", "missing start", "new process", "start conflict", "missing health start", "unverified health", "lost health", "newer", "grace"} {
		t.Run(change, func(t *testing.T) {
			target := writeOldBinary(t, t.TempDir(), "axis")
			h := &updateRestartHarness{}
			h.install(t)
			before, want := "1.0.0", "2.0.0"
			if change == "grace" {
				before = want
			}
			if change == "newer" {
				before = "2.1.0-rc.1"
			}
			s, u := stubStandaloneUpdate(t, target, before, want)
			if change == "grace" {
				s.metadata.Ready = false
				s.health.CacheReady = false
				s.health.RestartReady = false
			}
			if change == "ambiguous prefix" {
				u.tags["0.2.0"] = s.metadata.Commit + strings.Repeat("0", 31)
			}
			s.onRead = func() {
				if s.reads != 2 {
					return
				}
				switch change {
				case "PID":
					s.metadata.PID++
				case "lost owner":
					s.owner = 0
				case "foreign service":
					s.standalone = false
				case "commit":
					s.metadata.Commit = fixtureRevision("0.0.1")
				case "dirty":
					s.metadata.Commit += "-dirty"
				case "missing commit":
					s.metadata.Commit = ""
				case "metadata version":
					s.metadata.Version = want
				case "other file":
					s.metadata.Executable = writeOldBinary(t, t.TempDir(), "other")
				case "missing start":
					s.metadata.StartedAt = time.Time{}
				case "new process":
					s.metadata.StartedAt = s.metadata.StartedAt.Add(time.Minute)
				}
			}
			s.onProbe = func() {
				if s.probes == 2 {
					switch change {
					case "start conflict":
						s.health.StartedAt = s.health.StartedAt.Add(time.Second)
					case "missing health start":
						s.health.StartedAt = time.Time{}
					case "unverified health", "grace":
						s.health.BuildClean = false
					case "lost health":
						s.health = daemonIdentity{}
					}
				}
			}
			var out bytes.Buffer
			err := restartAfterUpdate(t.Context(), "127.0.0.1:1", u, want, &out)
			if err != nil || s.terminates+s.spawns != 0 || !strings.Contains(out.String(), "skipping") {
				t.Errorf("err=%v term=%d spawn=%d output=%s", err, s.terminates, s.spawns, out.String())
			}
			if change != "newer" && change != "ambiguous prefix" && s.probes < 2 {
				t.Error("did not reach final health observation")
			}
		})
	}
}

func TestUpdateStandaloneDisagreesAboutCache(t *testing.T) {
	for _, field := range []string{"ready", "stale", "error", "publication"} {
		t.Run(field, func(t *testing.T) {
			target := writeOldBinary(t, t.TempDir(), "axis")
			(&updateRestartHarness{}).install(t)
			s, u := stubStandaloneUpdate(t, target, "1.0.0", "2.0.0")
			// Both endpoints agree on overall readiness but disagree
			// on the underlying observation.
			s.metadata.LedgerUnavailable = true
			s.health.RestartReady = false
			switch field {
			case "ready":
				s.metadata.Ready = false
			case "stale":
				s.metadata.Stale = true
			case "error":
				s.metadata.LastError = "refresh failed"
			case "publication":
				s.metadata.PublicationID = "next"
			}
			err := restartAfterUpdate(t.Context(), "127.0.0.1:1", u, "2.0.0", io.Discard)
			if err != nil || s.terminates+s.spawns != 0 {
				t.Errorf("err=%v term=%d spawn=%d", err, s.terminates, s.spawns)
			}
		})
	}
}

func TestUpdateStandaloneAfterStop(t *testing.T) {
	for _, change := range []string{"timeout", "unit loaded", "listener appeared", "file replaced"} {
		t.Run(change, func(t *testing.T) {
			target := writeOldBinary(t, t.TempDir(), "axis")
			h := &updateRestartHarness{}
			h.install(t)
			s, u := stubStandaloneUpdate(t, target, "1.0.0", "2.0.0")
			s.onStop = func() {
				switch change {
				case "timeout":
					s.stopErr = context.DeadlineExceeded
				case "unit loaded":
					h.supervisor = supervisorSystemd
				case "listener appeared":
					s.owner = 1234
				case "file replaced":
					if err := os.Rename(target, target+".saved"); err != nil {
						t.Fatal(err)
					}
					writeOldBinary(t, filepath.Dir(target), "axis")
				}
			}
			err := restartAfterUpdate(t.Context(), "127.0.0.1:1", u, "2.0.0", io.Discard)
			if err == nil || s.terminates != 1 || s.spawns != 0 || (change != "timeout" && !strings.Contains(err.Error(), "manual recovery")) {
				t.Errorf("err=%v terminate=%d spawn=%d", err, s.terminates, s.spawns)
			}
		})
	}
}

func TestUpdateStandaloneResult(t *testing.T) {
	for _, change := range []string{"new listener", "different scope", "ownership lost during metadata", "wrong PID", "wrong revision", "dirty", "pending", "metadata stale", "start conflict", "wrong executable", "lost file"} {
		t.Run(change, func(t *testing.T) {
			target := writeOldBinary(t, t.TempDir(), "axis")
			(&updateRestartHarness{}).install(t)
			s, u := stubStandaloneUpdate(t, target, "1.0.0", "2.0.0")
			s.onSpawn = func() {
				switch change {
				case "new listener":
					s.owner++
				case "different scope":
					s.standalone = false
				case "ownership lost during metadata":
					s.onRead = func() { s.standalone = false }
				case "wrong PID":
					s.metadata.PID++
				case "wrong revision":
					s.health.Commit = fixtureRevision("1.0.0")
				case "dirty":
					s.health.BuildClean = false
				case "pending":
					s.health.RestartReady = false
				case "metadata stale":
					s.metadata.Stale = true
				case "start conflict":
					s.health.StartedAt = s.health.StartedAt.Add(time.Second)
				case "wrong executable":
					s.metadata.Executable = ""
				case "lost file":
					if err := os.Rename(target, target+".saved"); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := restartAfterUpdate(t.Context(), "127.0.0.1:1", u, "2.0.0", io.Discard)
			if err == nil || errors.Is(err, context.Canceled) || s.terminates != 1 || s.spawns != 1 {
				t.Errorf("err=%v term=%d spawn=%d", err, s.terminates, s.spawns)
			}
		})
	}
}

func TestUpdateManagedProcessContinuity(t *testing.T) {
	for _, sup := range []supervisorType{supervisorSystemd, supervisorLaunchd} {
		for _, change := range []string{"no listener", "old owner", "new owner", "changed owner", "newer daemon", "same PID", "other listener", "missing readiness", "missing cleanliness", "different revision", "unready metadata", "manager changed", "file changed"} {
			t.Run(map[supervisorType]string{supervisorSystemd: "systemd", supervisorLaunchd: "launchd"}[sup]+"/"+change, func(t *testing.T) {
				target := writeOldBinary(t, t.TempDir(), "axis")
				h := &updateRestartHarness{supervisor: sup, service: supervisedService{execPath: target, addr: "/service.sock"}}
				h.install(t)
				u := fixtureUpdate(t, target)
				deps := restartServiceDeps()
				initial := h.service.pid
				restartReadyDeadline = 30 * time.Millisecond
				skip := true
				switch change {
				case "no listener":
					deps.process.listener = nil
				case "old owner":
					deps.process.listener = func(context.Context, string) (int, error) { return 901, nil }
				case "new owner", "changed owner", "newer daemon":
					id := fixtureDaemon(current())
					probeUpdateHealth = func(context.Context, string) (daemonIdentity, error) {
						switch change {
						case "new owner":
							h.service.pid++
						case "changed owner":
							initial++
						case "newer daemon":
							id = fixtureDaemon("99.0.0-rc.1")
							u.tags[id.Version] = id.Commit
						}
						return id, nil
					}
					if change == "changed owner" {
						deps.process.listener = func(context.Context, string) (int, error) { return initial, nil }
					}
				default:
					skip = false
					action := deps.run
					deps.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
						b, err := action(ctx, name, args...)
						if change == "same PID" {
							h.service.pid = initial
						}
						return b, err
					}
					if change == "other listener" {
						deps.process.listener = func(context.Context, string) (int, error) { return initial, nil }
					}
					if change == "unready metadata" {
						deps.process.metadata = func(context.Context, string) (daemon.Metadata, error) {
							meta := fixtureMetadata(current(), 4242, target)
							meta.MeshRestartRequired = true
							return meta, nil
						}
					}
					restartFetchHealth = func(context.Context, string) (daemonIdentity, error) {
						id := fixtureDaemon(current())
						switch change {
						case "missing readiness":
							id.RestartReady = false
						case "missing cleanliness":
							id.BuildClean = false
						case "different revision":
							id.Commit = fixtureRevision("99.0.0")
						case "manager changed":
							h.supervisor = supervisorNone
						case "file changed":
							if err := os.Rename(target, target+".saved"); err != nil && !os.IsNotExist(err) {
								t.Fatal(err)
							}
						}
						return id, nil
					}
				}
				var out bytes.Buffer
				err := restartSupervisedDaemon(t.Context(), deps, "/default.sock", u, current(), &out)
				if skip {
					if err != nil || len(h.calls()) != 0 || !strings.Contains(out.String(), "skipping") {
						t.Errorf("expected skip: %v calls=%v out=%s", err, h.calls(), out.String())
					}
				} else if err == nil || len(h.calls()) != 1 || strings.Contains(out.String(), "serving current version") {
					t.Errorf("unverified result: %v calls=%v out=%s", err, h.calls(), out.String())
				}
			})
		}
	}
}

func TestUpdateSudoNeedsVerifiedResult(t *testing.T) {
	for _, change := range []string{"unready", "unverified", "different listener", "different build", "unready cache", "stale cache", "cache error"} {
		t.Run(change, func(t *testing.T) {
			target := writeOldBinary(t, t.TempDir(), "axis")
			home := t.TempDir()
			writeManagedUnit(t, home, target+" daemon start --addr /service.sock")
			h := &sudoRestartHarness{goos: "linux", inv: sudoInvoker{name: "op", uid: 1000, home: home}}
			h.install(t)
			u := fixtureUpdate(t, target)
			restartReadyDeadline = 30 * time.Millisecond
			restartFetchHealth = func(context.Context, string) (daemonIdentity, error) {
				id := fixtureDaemon(current())
				switch change {
				case "unready":
					id.RestartReady = false
				case "unready cache":
					id.CacheReady = false
				case "stale cache":
					id.CacheStale = true
				case "cache error":
					id.CacheError = "refresh failed"
				case "unverified":
					id.BuildClean = false
				case "different build":
					id.Commit = fixtureRevision("0.0.1")
				}
				return id, nil
			}
			if change == "different listener" {
				before := restartServiceDeps
				restartServiceDeps = func() daemonServiceDependencies {
					d := before()
					d.process.listener = func(context.Context, string) (int, error) { return 111, nil }
					return d
				}
			}
			var out bytes.Buffer
			err := restartAfterUpdate(t.Context(), "/default.sock", u, current(), &out)
			if err == nil || h.metaFetches != 0 || h.spawns != 0 || strings.Count(strings.Join(h.calls, "\n"), " restart ") != 1 || strings.Contains(out.String(), "serving current version") {
				t.Errorf("unverified sudo result: %v, calls=%d metadata=%d spawn=%d", err, len(h.calls), h.metaFetches, h.spawns)
			}
		})
	}
}

func TestUpdateStandbyBecomesReady(t *testing.T) {
	target := writeOldBinary(t, t.TempDir(), "axis")
	(&updateRestartHarness{}).install(t)
	s, u := stubStandaloneUpdate(t, target, current(), current())
	s.metadata.Ready = false
	s.health.CacheReady = false
	s.health.RestartReady = false
	s.onProbe = func() {
		if s.probes == 2 {
			s.metadata.Ready = true
			s.health.CacheReady = true
			s.health.RestartReady = true
		}
	}
	var out bytes.Buffer
	err := restartAfterUpdate(t.Context(), "127.0.0.1:1", u, current(), &out)
	if err != nil || s.terminates+s.spawns != 0 || !strings.Contains(out.String(), "became ready") {
		t.Fatalf("err=%v term=%d spawn=%d output=%s", err, s.terminates, s.spawns, out.String())
	}
}

func TestUpdateMetadataObservesOneEndpoint(t *testing.T) {
	t.Setenv("AXIS_API_TOKEN", "fixture")
	for _, kind := range []string{"authenticated", "duplicate", "redirect", "trailing"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/snapshot/meta" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("metadata request missing authentication or sent to a different resource")
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch kind {
				case "redirect":
					http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
				case "duplicate":
					_, _ = io.WriteString(w, `{"pid":111,"PID":222}`)
				case "trailing":
					_, _ = io.WriteString(w, `{"pid":111}{}`)
				default:
					_, _ = io.WriteString(w, `{"pid":111}`)
				}
			}))
			defer server.Close()
			meta, err := updateMetadata(t.Context(), server.Listener.Addr().String())
			if (kind == "authenticated") != (err == nil && meta.PID == 111) || (kind != "authenticated" && err == nil) {
				t.Errorf("metadata pid=%d err=%v", meta.PID, err)
			}
		})
	}
}
