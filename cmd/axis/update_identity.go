package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/mod/semver"

	"github.com/toasterbook88/axis/internal/api"
	axisbuildinfo "github.com/toasterbook88/axis/internal/buildinfo"
	"github.com/toasterbook88/axis/internal/persist"
)

// Ignore new metadata fields, but never let a duplicate field overwrite a
// decision. Both the tag service and the daemon return extensible objects.
func readIdentityJSON(r io.Reader, dst any) error {
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(data) > limit {
		return fmt.Errorf("cannot read bounded identity metadata")
	}
	var raw json.RawMessage
	if err := persist.DecodeStrictJSON(data, &raw); err != nil {
		return fmt.Errorf("invalid identity metadata")
	}
	return json.Unmarshal(raw, dst)
}

// Fetch a fixed page once. Never interpolate an installed version or
// revision into a network request. An absent tag cannot authorize a write.
type releaseTags map[string]string

// Network and build evidence must be valid as supplied. Operator-facing
// version comparisons also accept whitespace and an omitted v prefix.
func validReleaseTag(tag string) bool { return semver.IsValid(tag) }

func fetchReleaseTags() (releaseTags, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/tags?per_page=100", updateAPIBase, updateOwner, updateRepo)
	resp, err := updateGetFunc(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub tag API returned %d", resp.StatusCode)
	}
	var page []struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := readIdentityJSON(resp.Body, &page); err != nil || len(page) == 0 || len(page) > 100 {
		return nil, fmt.Errorf("invalid tag list")
	}
	tags := make(releaseTags)
	for _, tag := range page {
		if !validReleaseTag(tag.Name) {
			continue
		}
		v := strings.TrimPrefix(tag.Name, "v")
		sha := tag.Commit.SHA
		if _, dup := tags[v]; dup || len(sha) != 40 {
			return nil, fmt.Errorf("ambiguous or invalid release tag")
		}
		if _, err := hex.DecodeString(sha); err != nil {
			return nil, fmt.Errorf("invalid tag revision")
		}
		tags[v] = strings.ToLower(sha)
	}
	if len(tags) == 0 {
		return nil, fmt.Errorf("no release tags in response")
	}
	return tags, nil
}

// A Go module can contain more than one command. Keep broad discovery
// separate from the evidence required to overwrite a file.
type updateBuild struct {
	source        axisbuildinfo.Source
	command       bool
	moduleVersion string
	displayStamp  string // process-only fallback, never used as source evidence
}

func inspectBuild(bi *buildinfo.BuildInfo) updateBuild {
	if bi == nil {
		return updateBuild{}
	}
	return updateBuild{
		source:        axisbuildinfo.ReadSource(bi),
		command:       bi.Path == axisModulePath+"/cmd/axis" && bi.Main.Path == axisModulePath && bi.Main.Replace == nil,
		moduleVersion: bi.Main.Version,
	}
}

func (b updateBuild) display() string {
	rev := orDefault(b.source.Revision, orDefault(b.displayStamp, "unknown"))
	if b.source.Dirty {
		return updateField(rev) + "-dirty"
	}
	return updateField(rev)
}

// A blank reason is the only affirmative result. Never use a display
// abbreviation, the running process or a version comparison as file proof.
func (b updateBuild) refusal(version string, tags releaseTags) string {
	switch {
	case !b.command:
		return "unverified command"
	case b.source.Dirty:
		return "dirty working tree"
	case !b.source.Clean || b.source.Revision == "":
		return "unverified source revision"
	case b.source.GOOS != runtime.GOOS || b.source.GOARCH != runtime.GOARCH:
		return "incompatible or unverified platform"
	case !validReleaseTag(b.moduleVersion) || b.moduleVersion != "v"+version:
		return "unverified module version"
	case tags[version] == "":
		return "unverified release tag"
	case b.source.Revision != tags[version]:
		return "revision differs from release tag"
	}
	return ""
}

var processUpdateBuild = func() updateBuild {
	info, _ := debug.ReadBuildInfo()
	return runningBuild(inspectBuild(info), axisbuildinfo.ResolvedCommit())
}

func runningBuild(b updateBuild, stamp string) updateBuild {
	if !b.source.MatchesDisplay(stamp) {
		b.source.Clean = false
	}
	if b.source.Revision == "" {
		b.displayStamp = strings.TrimSuffix(stamp, "-dirty")
		b.source.Dirty = b.source.Dirty || strings.HasSuffix(stamp, "-dirty")
	}
	return b
}

var archiveUpdateBuild = func(data []byte) updateBuild {
	bi, err := buildinfo.Read(bytes.NewReader(data))
	if err != nil {
		return updateBuild{}
	}
	return inspectBuild(bi)
}

func (tags releaseTags) sameRelease(version, latest string) bool {
	return tags[latest] != "" && tags[latest] == tags[version]
}

func (tags releaseTags) checkFile(info installInfo, selfPath string) string {
	if reason := info.Build.refusal(info.Version, tags); reason != "" {
		return reason
	}
	if selfPath != "" && (sameFile(info.Path, selfPath) || sameFile(info.Resolved, selfPath)) {
		process := processUpdateBuild()
		if why := process.refusal(axisbuildinfo.Version, tags); why != "" {
			return "running build: " + why
		}
		if info.Version != axisbuildinfo.Version || process != info.Build {
			return "running build differs from file"
		}
	}
	return ""
}

var probeUpdateHealth = versionQueryDaemon

func (tags releaseTags) daemonReason(id daemonIdentity) string {
	version := strings.TrimPrefix(id.Version, "v")
	tag := tags[version]
	switch {
	case !id.consistent():
		return "conflicting daemon health"
	case !validReleaseTag("v"+version) || tag == "" || id.Commit == "":
		return "unverified daemon revision"
	case !id.BuildClean || strings.HasSuffix(id.Commit, "-dirty"):
		return "unverified daemon cleanliness"
	case len(tag) != 40 || tag != strings.ToLower(id.Commit):
		return "daemon revision differs from release tag"
	}
	return ""
}

// Use the same user, service and socket rules as an update restart. The
// service path is configuration, not proof of the running process's path.
func reportUpdateDaemon(ctx context.Context, out io.Writer, tags releaseTags, process updateBuild) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	deps := restartServiceDeps()
	deps.verifyLoaded = true
	addr := api.DefaultAddr()
	inv, sudo, err := lookupSudoInvoker()
	if err != nil {
		fmt.Fprintln(out, "Daemon: unobserved (unknown user)")
		return
	}
	if sudo {
		deps = deps.forSudoInvoker(inv)
		addr = filepath.Join(persist.AxisDirIn(inv.home), "axis.sock")
	}
	sup, svc, err := detectSupervisor(ctx, deps)
	if err != nil {
		fmt.Fprintln(out, "Daemon: unobserved (service lookup failed)")
		return
	}
	if sup != supervisorNone {
		fmt.Fprintf(out, "Service executable: %s\n", updateField(orDefault(svc.execPath, "unknown")))
		addr = orDefault(svc.addr, addr)
	}
	id, err := probeUpdateHealth(ctx, addr)
	if err != nil {
		fmt.Fprintln(out, "Daemon: unobserved (no health response)")
		return
	}
	fmt.Fprintf(out, "Daemon: v%s commit %s", displayVersion(strings.TrimPrefix(id.Version, "v")), updateField(orDefault(id.Commit, "unknown")))
	if reason := tags.daemonReason(id); reason != "" {
		fmt.Fprintf(out, " (%s, automatic restart disabled)", reason)
	}
	fmt.Fprintln(out)
	if process.differs(id.Commit) {
		fmt.Fprintln(out, "Warning: daemon revision differs from running CLI")
	}
}

// Escape terminal controls from status fields without altering comparisons.
func updateField(value string) string {
	if strings.IndexFunc(value, func(r rune) bool { return !strconv.IsPrint(r) }) >= 0 {
		return strconv.Quote(value)
	}
	return value
}

func (b updateBuild) differs(rev string) bool {
	shown := orDefault(b.source.Revision, b.displayStamp)
	return rev != "" && shown != "" && !axisbuildinfo.SameCommit(rev, shown)
}

// Only successful replacements participate in the restart decision.
// Manual daemon restarts use the zero value and retain their own behavior.
type installedUpdate struct {
	files  map[string]os.FileInfo
	tags   releaseTags
	digest [sha256.Size]byte
}

func newInstalledUpdate(binary []byte, tags releaseTags) installedUpdate {
	return installedUpdate{
		files:  make(map[string]os.FileInfo),
		tags:   tags,
		digest: sha256.Sum256(binary),
	}
}

// An in-place rewrite can preserve inode, size and modification time.
// Compare contents via a regular descriptor, checking that the path
// still refers to that installation after the bounded read.
func installationDigest(path string, expected os.FileInfo) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	if expected == nil || !expected.Mode().IsRegular() || expected.Size() <= 0 {
		return digest, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return digest, false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !sameInstallation(fi, expected) {
		return digest, false
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, expected.Size())); err != nil || n != expected.Size() {
		return digest, false
	}
	if fi, err := os.Lstat(path); err != nil || !sameInstallation(fi, expected) {
		return digest, false
	}
	copy(digest[:], h.Sum(nil))
	return digest, true
}

// Store a regular file at its physical path just after the successful
// replacement. Re-resolving two equal strings later is not identity proof.
func (u installedUpdate) record(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(resolved) || resolved != path {
		return false
	}
	file, err := os.Lstat(resolved)
	if err != nil || !file.Mode().IsRegular() {
		return false
	}
	if sum, ok := installationDigest(resolved, file); !ok || sum != u.digest {
		return false
	}
	u.files[resolved] = file
	return true
}

func sameInstallation(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Mode() == b.Mode() &&
		a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (u installedUpdate) replaced(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	file := u.files[resolved]
	if file == nil || file.Mode().Perm()&0111 == 0 {
		return false
	}
	sum, ok := installationDigest(resolved, file)
	return ok && sum == u.digest
}

func (u installedUpdate) allowRestart(ctx context.Context, addr, want string, out io.Writer) (daemonIdentity, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id, err := probeUpdateHealth(ctx, addr)
	if err != nil || ctx.Err() != nil {
		fmt.Fprintln(out, "Daemon health unobserved, skipping automatic restart.")
		return id, false
	}
	if reason := u.tags.daemonReason(id); reason != "" {
		fmt.Fprintf(out, "Warning: %s, skipping automatic restart. Preserve the running build.\n", reason)
		return id, false
	}
	order, err := compareReleaseVersions(id.Version, want)
	if !validReleaseTag("v"+want) || len(u.tags[want]) != 40 || err != nil || order > 0 {
		fmt.Fprintln(out, "Newer daemon or unverified release, skipping automatic restart.")
		return id, false
	}
	return id, true
}
