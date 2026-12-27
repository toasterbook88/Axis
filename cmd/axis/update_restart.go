package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
)

// Pin the address, service, PID and physical installation rather than
// rediscovering a restart target after each potentially slow observation.
type updateRestart struct {
	installedUpdate
	deps     daemonServiceDependencies
	sup      supervisorType
	svc      supervisedService
	physical string
	want     string
}

func (r updateRestart) installed(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && resolved == r.physical && r.replaced(r.physical)
}

func (r updateRestart) owner(ctx context.Context, pid int) bool {
	sup, svc, err := detectSupervisor(ctx, r.deps)
	if err != nil || sup != r.sup {
		return false
	}
	if sup != supervisorNone && (svc.pid != pid || !r.svc.sameUnit(svc)) {
		return false
	}
	p := r.deps.process
	return p.owns(ctx, r.svc.addr, pid) && (sup != supervisorNone || p.standalone != nil && p.standalone(pid)) && r.installed(r.svc.execPath)
}

func (u installedUpdate) restartThroughSupervisor(ctx context.Context, deps daemonServiceDependencies, sup supervisorType, svc supervisedService, want string, out io.Writer) error {
	path, err := filepath.EvalSymlinks(svc.execPath)
	if err != nil || !filepath.IsAbs(svc.execPath) || !u.replaced(path) {
		fmt.Fprintf(out, "Warning: service exec path %s was not updated; skipping daemon restart\n", orDefault(svc.execPath, "unknown"))
		return nil
	}
	if !svc.literalAddress() || svc.unit == nil || !deps.process.owns(ctx, svc.addr, svc.pid) {
		fmt.Fprintln(out, "Cannot verify the service, address or listener, skipping automatic restart.")
		return nil
	}
	r := updateRestart{u, deps, sup, svc, path, want}
	if _, ok := u.allowRestart(ctx, svc.addr, want, out); !ok {
		return nil
	}
	if !r.owner(ctx, svc.pid) {
		fmt.Fprintln(out, "Service or listener changed, skipping automatic restart.")
		return nil
	}
	if err := restartViaSupervisor(ctx, deps, sup, out); err != nil {
		return err
	}
	return r.wait(ctx, 0, out)
}

// A display abbreviation is corroboration only. Health must independently
// establish the full tagged revision and a clean build.
func (r updateRestart) matches(meta daemon.Metadata, id daemonIdentity, pid int) bool {
	prefix := strings.ToLower(meta.Commit)
	commit := strings.ToLower(id.Commit)
	// The public health payload formats start time to whole seconds.
	if meta.PID != pid || meta.StartedAt.IsZero() || id.StartedAt.IsZero() ||
		meta.StartedAt.Unix() != id.StartedAt.Unix() || meta.Version != id.Version ||
		meta.Ready != id.CacheReady || meta.Stale != id.CacheStale || meta.LastError != id.CacheError ||
		meta.PublicationID != id.PublicationID || meta.RefreshCount != id.RefreshCount || !meta.CollectedAt.Equal(id.CollectedAt) ||
		len(prefix) < 7 || !strings.HasPrefix(commit, prefix) || !r.installed(meta.Executable) {
		return false
	}
	for _, revision := range r.tags {
		if revision != commit && strings.HasPrefix(revision, prefix) {
			return false
		}
	}
	return true
}

func (r updateRestart) standaloneEvidence(ctx context.Context, out io.Writer) (daemon.Metadata, bool) {
	svc, p := r.svc, r.deps.process
	id, ok := r.allowRestart(ctx, svc.addr, r.want, out)
	if !ok || !r.owner(ctx, svc.pid) {
		return daemon.Metadata{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	meta, err := p.metadata(ctx, svc.addr)
	return meta, err == nil && r.matches(meta, id, svc.pid) &&
		id.RestartReady == meta.Serving(id.Version) && ctx.Err() == nil
}

func (u installedUpdate) restartStandalone(ctx context.Context, deps daemonServiceDependencies, addr, want string, out io.Writer) error {
	exe, err := restartSpawnExecutable()
	if err != nil || !u.replaced(exe) {
		fmt.Fprintf(out, "Warning: this binary (%s) was not updated; skipping standalone daemon restart. Restart the daemon from an updated install.\n", orDefault(exe, "unknown path"))
		return nil
	}
	path, err := filepath.EvalSymlinks(exe)
	svc := supervisedService{addr: addr, execPath: exe}
	p := deps.process
	if err != nil || !svc.literalAddress() || deps.asInvoker || p.listener == nil || p.standalone == nil || p.metadata == nil || p.prepareStop == nil || p.spawn == nil {
		fmt.Fprintln(out, "Cannot verify standalone ownership, skipping automatic restart.")
		return nil
	}
	svc.pid, err = p.listener(ctx, addr)
	if err != nil || svc.pid <= 1 {
		fmt.Fprintln(out, "Daemon listener unobserved, skipping standalone daemon restart.")
		return nil
	}
	r := updateRestart{u, deps, supervisorNone, svc, path, want}
	initial, ok := r.standaloneEvidence(ctx, out)
	if !ok {
		fmt.Fprintln(out, "Unverified standalone daemon, skipping automatic restart.")
		return nil
	}
	if initial.Serving(want) {
		fmt.Fprintf(out, "AXIS daemon already fresh on %s\n", addr)
		return nil
	}
	stop, release, err := p.prepareStop(svc.pid)
	if err != nil {
		fmt.Fprintln(out, "Cannot identify standalone daemon, skipping automatic restart.")
		return nil
	}
	defer release()
	grace := time.Now().Add(restartGraceWindow)
	for {
		if daemonIsStartingUp(initial, want) && time.Now().Before(grace) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(restartPollInterval):
			}
		}
		next, ok := r.standaloneEvidence(ctx, out)
		if !ok || !initial.StartedAt.Equal(next.StartedAt) || next.Commit != initial.Commit || next.Version != initial.Version ||
			next.Executable != initial.Executable || !r.owner(ctx, svc.pid) || ctx.Err() != nil {
			fmt.Fprintln(out, "Standalone daemon changed, skipping automatic restart.")
			return nil
		}
		if next.Serving(want) {
			fmt.Fprintf(out, "AXIS daemon became ready on %s\n", addr)
			return nil
		}
		if !daemonIsStartingUp(next, want) || !time.Now().Before(grace) {
			break
		}
		initial = next
	}
	if err := stop(ctx); err != nil {
		return fmt.Errorf("could not confirm daemon exit, check the service before restarting: %w", err)
	}
	sup, _, err := detectSupervisor(ctx, deps)
	pid, listenErr := p.listener(ctx, addr)
	if err != nil || sup != supervisorNone || listenErr != nil || pid != 0 || !r.installed(exe) || ctx.Err() != nil {
		return fmt.Errorf("old daemon stopped, restart conditions changed on %s, manual recovery may be needed", addr)
	}
	spawned, err := p.spawn(path, addr)
	if err != nil || spawned <= 1 || spawned == svc.pid {
		return fmt.Errorf("old daemon stopped, cannot confirm new daemon on %s, manual recovery may be needed", addr)
	}
	return r.wait(ctx, spawned, out)
}

// A result needs evidence from the new process. Readiness alone could be
// coming from an unrelated listener or the old service.
func (r updateRestart) ready(ctx context.Context, spawned int) bool {
	pid := spawned
	if r.sup != supervisorNone {
		sup, svc, err := detectSupervisor(ctx, r.deps)
		if err != nil || sup != r.sup || !r.svc.sameUnit(svc) {
			return false
		}
		pid = svc.pid
	}
	p := r.deps.process
	if pid <= 1 || pid == r.svc.pid || !p.owns(ctx, r.svc.addr, pid) ||
		(r.sup == supervisorNone && (p.standalone == nil || !p.standalone(pid))) {
		return false
	}
	id, err := restartFetchHealth(ctx, r.svc.addr)
	if err != nil || id.Version != r.want || !id.RestartReady || r.tags.daemonReason(id) != "" {
		return false
	}
	// Under sudo, never use root's token or read the invoking user's.
	if !r.deps.asInvoker {
		if p.metadata == nil {
			return false
		}
		meta, err := p.metadata(ctx, r.svc.addr)
		if err != nil || !r.matches(meta, id, pid) || !meta.Serving(r.want) {
			return false
		}
	}
	return r.owner(ctx, pid) && ctx.Err() == nil
}

func (r updateRestart) wait(ctx context.Context, spawned int, out io.Writer) error {
	wait, cancel := context.WithTimeout(ctx, restartReadyDeadline)
	defer cancel()
	ticker := time.NewTicker(restartPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-wait.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("could not verify daemon readiness and version v%s after restart on %s", r.want, r.svc.addr)
		case <-ticker.C:
			probe, done := context.WithTimeout(wait, 2*time.Second)
			ready := r.ready(probe, spawned)
			done()
			if ready {
				fmt.Fprintf(out, "AXIS daemon restarted and serving current version (v%s)\n", r.want)
				return nil
			}
		}
	}
}
