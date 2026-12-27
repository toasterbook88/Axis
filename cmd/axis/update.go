package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/api"
	axisbuildinfo "github.com/toasterbook88/axis/internal/buildinfo"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/versioncmp"
)

const (
	updateOwner = "toasterbook88"
	updateRepo  = "axis"
	// axisModulePath is the Go module path used to verify a candidate is AXIS
	// without executing it (via debug/buildinfo.ReadFile).
	axisModulePath = "github.com/toasterbook88/axis"
)

// updateAPIBase and updateGetFunc are vars so tests can override them.
var (
	updateAPIBase = "https://api.github.com"
	updateGetFunc = func(rawURL string) (*http.Response, error) {
		return safeGet(rawURL)
	}
	// inspectBinary is swappable in tests.
	inspectBinary = inspectAxisInstall
)

// allowedUpdateHosts is the set of HTTPS hosts the updater may contact,
// including on every redirect hop. release-assets.githubusercontent.com is the
// CDN host GitHub's release download redirects resolve to today.
var allowedUpdateHosts = []string{
	"api.github.com",
	"github.com",
	"objects.githubusercontent.com",
	"releases.githubusercontent.com",
	"release-assets.githubusercontent.com",
}

// maxUpdateRedirects caps how many redirects safeGet will follow.
const maxUpdateRedirects = 5

func isAllowedUpdateHost(host string) bool {
	return slices.Contains(allowedUpdateHosts, host)
}

// newUpdateHTTPClient returns a client that refuses to follow a redirect to any
// host outside allowedUpdateHosts or to a non-HTTPS scheme. Factorable so tests
// can drive TLS test servers.
func newUpdateHTTPClient(rt http.RoundTripper) *http.Client {
	return &http.Client{
		Timeout:       60 * time.Second,
		Transport:     rt,
		CheckRedirect: newUpdateRedirectPolicy(),
	}
}

// newUpdateRedirectPolicy returns the CheckRedirect function shared by the
// update HTTP client: HTTPS-only, allowlisted hosts only, capped hop count.
func newUpdateRedirectPolicy() func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		// via holds the original request plus every hop already followed, so
		// len(via) == maxUpdateRedirects while deciding the last allowed hop.
		if len(via) > maxUpdateRedirects {
			return fmt.Errorf("stopped after %d redirects", maxUpdateRedirects)
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to %q refused: only HTTPS downloads are permitted", req.URL.Scheme)
		}
		if !isAllowedUpdateHost(req.URL.Host) {
			return fmt.Errorf("redirect host %q is not an allowed GitHub domain", req.URL.Host)
		}
		return nil
	}
}

func updateCmd() *cobra.Command {
	var checkOnly bool
	var updateAll bool
	var targetPaths []string
	var noRestart bool

	cmd := &cobra.Command{
		Use:  "update",
		Args: cobra.NoArgs,
		// Short must not contain the substring "discover" — root help tests
		// assert the old `discover` command is gone via that token.
		Short: "Update the axis binary to the latest published release",
		Long: "Check GitHub Releases for the latest published axis version and install it in-place.\n\n" +
			"By default, updates only the currently running installation (bounded self-update).\n" +
			"Other known installs on $PATH and common locations are reported as shadows but not\n" +
			"modified unless you pass --all (or target one path with --path).\n\n" +
			"Before replacing any file, axis verifies:\n" +
			"  • Go build identity (module path " + axisModulePath + ") without executing it\n" +
			"  • clean full Git revision matching its version tag and this platform\n" +
			"  • per-target version (never silently downgrades a newer install)\n" +
			"  • package-manager ownership (Homebrew/Nix/… paths are skipped)\n\n" +
			"Use --check to inspect the running CLI, daemon and other installs without installing.\n" +
			"Use --all to refresh every validated install that is older than the latest release.\n" +
			"Use --path to select one file. It cannot bypass identity checks.\n" +
			"Only builds verified against the first 100 repository tags can be replaced.\n" +
			"Automatic restart requires a verified clean daemon and a replaced executable.\n" +
			"Use --no-restart to skip restarting the daemon after a successful update.",
		RunE: func(cmd *cobra.Command, args []string) error {
			var targetPath string
			if len(targetPaths) > 1 {
				return fmt.Errorf("--path may be specified only once")
			}
			if len(targetPaths) == 1 {
				targetPath = targetPaths[0]
				if strings.TrimSpace(targetPath) == "" {
					return fmt.Errorf("--path requires a nonempty install path")
				}
				if updateAll {
					return fmt.Errorf("--path and --all cannot be combined")
				}
			}
			return runUpdate(cmd, checkOnly, updateAll, targetPath, noRestart)
		},
	}
	cmd.Flags().BoolVarP(&checkOnly, "check", "c", false, "report update status for the running binary and known shadows without installing")
	cmd.Flags().BoolVar(&updateAll, "all", false, "update all validated older installs (PATH + common locations), not only the running binary")
	cmd.Flags().StringArrayVar(&targetPaths, "path", nil, "update a specific axis binary at this `path` (once only)")
	cmd.Flags().BoolVar(&noRestart, "no-restart", false, "skip restarting the daemon after a successful update")
	return cmd
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	// Digest is the GitHub API's "digest" field, e.g. "sha256:<hex>".
	Digest string `json:"digest"`
}

// installInfo describes one on-disk candidate after identity inspection.
type installInfo struct {
	// Path is the discovered install path (absolute; may be a symlink).
	Path string
	// Resolved follows every symlink, including parent directories.
	Resolved string
	// IsSymlink is true when Path is a symbolic link.
	IsSymlink bool
	Build     updateBuild
	// Version is the embedded release version when known (no leading v).
	Version string
	// ManagedBy is non-empty when the path is owned by a package manager.
	ManagedBy string
	// IsAxis is true when Go buildinfo identifies the AXIS module.
	IsAxis bool
	// Unverified distinguishes unavailable metadata from a known other command.
	Unverified bool
	// Reason explains skip/invalid when IsAxis is false or version is unusable.
	Reason string
}

func runUpdate(cmd *cobra.Command, checkOnly, updateAll bool, targetPath string, noRestart bool) error {
	out := cmd.OutOrStdout()
	current := axisbuildinfo.Version
	fmt.Fprintf(out, "Current version: v%s\n", current)
	if axisbuildinfo.UpdateManagedBy != "" {
		fmt.Fprintf(out, "Managed by:      %s\n", axisbuildinfo.UpdateManagedBy)
	}
	fmt.Fprintln(out, "Checking for updates...")
	self := resolveSelfPath()
	shadows := listKnownInstallPaths(self)
	rel, err := fetchLatestRelease()
	if err != nil {
		if checkOnly {
			fmt.Fprintln(out, "Latest release unavailable. Local identities are unverified.")
			reportCheck(cmd, nil, self, shadows, targetPath, "", 0)
		}
		return fmt.Errorf("checking latest release: %w", err)
	}
	latest := strings.TrimPrefix(rel.TagName, "v")
	relation, err := compareReleaseVersions(current, latest)
	if err != nil {
		return fmt.Errorf("comparing versions: %w", err)
	}
	fmt.Fprintf(out, "Latest version:  v%s\n", latest)

	if !checkOnly {
		if len(shadows) > 0 {
			fmt.Fprintf(out, "Other known install paths: %d (use --check for details)\n", len(shadows))
		}
		if !updateAll && targetPath == "" {
			if axisbuildinfo.UpdateManagedBy != "" {
				fmt.Fprintln(out, "Refusing in-place update. Please use your package manager to upgrade.")
				return nil
			}
			if relation > 0 {
				fmt.Fprintln(out, "Current build is newer than the latest published release.")
				fmt.Fprintln(out, "Refusing to downgrade the currently running binary.")
				return nil
			}
		}
	}

	tags, err := fetchReleaseTags()
	if err != nil {
		fmt.Fprintln(out, "Release revisions unverified: tag list unavailable.")
	}
	if checkOnly {
		reportCheck(cmd, tags, self, shadows, targetPath, latest, relation)
		return nil
	}
	if tags[latest] == "" {
		return fmt.Errorf("cannot verify latest release tag, refusing to update")
	}
	targets, err := selectUpdateTargets(targetPath, updateAll, self)
	if err != nil {
		return err
	}
	return installRelease(cmd, rel, latest, targets, self, tags, noRestart, cmd.ErrOrStderr(), out)
}

func reportCheck(cmd *cobra.Command, tags releaseTags, self string, shadows []string, explicit, latest string, relation int) {
	out := cmd.OutOrStdout()
	process := processUpdateBuild()
	current := axisbuildinfo.Version
	fmt.Fprintf(out, "Running CLI: %s v%s commit %s\n", orDefault(self, "unknown path"), current, process.display())
	reportUpdateDaemon(cmd.Context(), out, tags, process)
	info, err := inspectBinary(self)
	reason := tags.checkFile(info, self)
	if err != nil || !info.IsAxis {
		reason = "unverified file at running path"
	} else {
		if process.differs(info.Build.source.Revision) ||
			(process.moduleVersion != "" && info.Build.moduleVersion != "" && process.moduleVersion != info.Build.moduleVersion) ||
			(process.source.Clean && info.Build.source.Dirty) || (process.source.Dirty && info.Build.source.Clean) {
			fmt.Fprintf(out, "File at running path differs: v%s commit %s\n", displayVersion(info.Version), info.Build.display())
		} else if reason != "" {
			fmt.Fprintf(out, "File at running path: v%s commit %s\n", displayVersion(info.Version), info.Build.display())
		}
	}
	if info.ManagedBy != "" && info.ManagedBy != axisbuildinfo.UpdateManagedBy {
		fmt.Fprintf(out, "Managed by:      %s\n", info.ManagedBy)
	}
	if reason != "" {
		fmt.Fprintf(out, "Running binary: protected (%s). Preserve this build and review local changes.\n", reason)
	}
	switch {
	case relation > 0:
		fmt.Fprintf(out, "Running binary: newer than the latest published release (v%s > v%s).\n", current, latest)
	case reason != "":
	case relation == 0 && !tags.sameRelease(current, latest):
		fmt.Fprintln(out, "Running binary: same version precedence, latest revision differs or is unverified.")
	case relation == 0:
		fmt.Fprintf(out, "Running binary: already up to date (v%s).\n", current)
	case info.ManagedBy != "" || axisbuildinfo.UpdateManagedBy != "":
		fmt.Fprintln(out, "Use your package manager to upgrade.")
	case tags[latest] != "" && explicit == "":
		fmt.Fprintf(out, "Running binary: update available v%s → v%s. Run `axis update` to install.\n", current, latest)
	}

	if explicit != "" {
		abs, err := absoluteInstallPath(explicit)
		if err == nil && abs != self && !slices.Contains(shadows, abs) {
			shadows = append(shadows, explicit)
		}
	}
	// Display all aliases, but count the same physical destination only once.
	stale := make(map[string]bool)
	canUpdateAll := reason == "" && tags[latest] != "" && explicit == ""
	for _, path := range shadows {
		label := "Shadow"
		if explicit != "" && sameFile(path, explicit) {
			label = "Target"
		}
		info, err := inspectBinary(path)
		if err != nil || !info.IsAxis {
			if err != nil || (info.Unverified && info.ManagedBy == "") {
				canUpdateAll = false
			}
			status := "unverified AXIS file"
			if info.ManagedBy != "" {
				status += ", managed/" + updateField(info.ManagedBy) + ", skipped"
			}
			fmt.Fprintf(out, "%s (%s): %s\n", label, status, updateField(path))
			continue
		}
		why := tags.checkFile(info, self)
		rel, cmpErr := compareReleaseVersions(info.Version, latest)
		status := ""
		switch {
		case info.ManagedBy != "":
			status = "managed/" + info.ManagedBy + ", skipped"
			if why != "" {
				status += ", " + why
			}
		case why != "" || cmpErr != nil:
			status = "protected: " + orDefault(why, "unverified version")
			canUpdateAll = false
		case rel < 0:
			status = "stale"
			stale[orDefault(info.Resolved, info.Path)] = true
		case rel > 0:
			status = "newer, will not be downgraded"
		case !tags.sameRelease(info.Version, latest):
			status = "same version precedence, latest revision differs or is unverified"
		default:
			status = "current"
		}
		fmt.Fprintf(out, "%s (%s): %s v%s commit %s\n", label, status, info.Path, displayVersion(info.Version), info.Build.display())
		if process.differs(info.Build.source.Revision) {
			fmt.Fprintf(out, "Warning: %s revision differs from running CLI\n", strings.ToLower(label))
		}
	}
	if len(stale) > 0 && canUpdateAll {
		fmt.Fprintf(out, "Run `axis update --all` to refresh %d stale shadow install(s).\n", len(stale))
	}
}

func displayVersion(v string) string {
	if v == "" {
		return "unknown"
	}
	return updateField(v)
}

func selectUpdateTargets(explicitPath string, updateAll bool, selfPath string) ([]string, error) {
	if explicitPath != "" {
		return []string{explicitPath}, nil
	}
	if selfPath == "" {
		return nil, fmt.Errorf("could not determine the running axis binary path")
	}
	targets := []string{selfPath}
	if updateAll {
		targets = append(targets, discoverInstallPaths(selfPath, true)...)
	}
	return targets, nil
}

func compareReleaseVersions(current, latest string) (int, error) {
	return versioncmp.Compare(current, latest)
}

func axisBinaryName() string {
	if runtime.GOOS == "windows" {
		return "axis.exe"
	}
	return "axis"
}

// commonAxisInstallCandidates returns well-known install paths that often shadow
// each other when operators mix go install, make install-user, and system paths.
func commonAxisInstallCandidates() []string {
	name := axisBinaryName()
	var out []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out,
			filepath.Join(home, ".local", "bin", name),
			filepath.Join(home, "go", "bin", name),
		)
	}
	out = append(out,
		filepath.Join("/usr/local/bin", name),
		filepath.Join("/opt/homebrew/bin", name),
	)
	return out
}

// listKnownInstallPaths returns other install paths (not the running binary)
// found on $PATH and in common locations. Symlinks are kept as the install
// path (not resolved) so ownership checks can inspect the destination separately.
func listKnownInstallPaths(selfPath string) []string {
	return discoverInstallPaths(selfPath, false)
}

// Keep every spelling during updates. A symlink pointing to the running
// file now could point somewhere else by the end of a download.
func discoverInstallPaths(selfPath string, includeAliases bool) []string {
	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		abs, err := absoluteInstallPath(p)
		if err != nil || abs == selfPath || (!includeAliases && sameFile(abs, selfPath)) {
			return
		}
		if seen[abs] {
			return
		}
		info, err := os.Lstat(abs)
		if err != nil || info.IsDir() {
			return
		}
		seen[abs] = true
		paths = append(paths, abs)
	}

	name := axisBinaryName()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		add(dir + string(os.PathSeparator) + name)
	}
	for _, c := range commonAxisInstallCandidates() {
		add(c)
	}
	return paths
}

// Keep the exact spelling until symlinks have been resolved. Abs or
// Join would clean link/.. and could select an unrelated installation.
func absoluteInstallPath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty install path")
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + string(os.PathSeparator) + path, nil
}

func sameFile(a, b string) bool {
	left, err := absoluteInstallPath(a)
	if err != nil {
		return false
	}
	right, err := absoluteInstallPath(b)
	if err != nil {
		return false
	}
	if left == right {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(left)
	rb, err2 := filepath.EvalSymlinks(right)
	return err1 == nil && err2 == nil && ra == rb
}

// resolveSelfPath returns the absolute path of the running binary without
// forcing symlink resolution for the install path (Lstat identity). When the
// executable path cannot be determined, returns "".
func resolveSelfPath() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(self)
	if err != nil {
		return self
	}
	return abs
}

// inspectAxisInstall validates that path is an AXIS binary without executing it,
// reads version metadata when available, and detects package-manager ownership.
func inspectAxisInstall(path string) (installInfo, error) {
	info := installInfo{Path: path}
	abs, err := absoluteInstallPath(path)
	if err != nil {
		return info, err
	}
	info.Path = abs
	fi, err := os.Lstat(info.Path)
	if err != nil {
		return info, err
	}
	if fi.IsDir() {
		info.Unverified = true
		info.Reason = "is a directory"
		return info, nil
	}

	info.IsSymlink = fi.Mode()&os.ModeSymlink != 0
	resolved, err := filepath.EvalSymlinks(info.Path)
	if err != nil {
		return info, err
	}
	info.Resolved = resolved
	fi, err = os.Stat(resolved)
	if err != nil {
		return info, err
	}
	if !fi.Mode().IsRegular() {
		info.Unverified = true
		info.Reason = "not a regular file"
		return info, nil
	}

	info.ManagedBy, err = installOwner(info.Path, resolved)
	if err != nil {
		return info, err
	}

	// The process may outlive the file it started from. Read the
	// destination even when it is the CLI's own path.
	if self := resolveSelfPath(); self != "" && sameFile(resolved, self) && axisbuildinfo.UpdateManagedBy != "" {
		info.ManagedBy = axisbuildinfo.UpdateManagedBy
	}
	bi, err := buildinfo.ReadFile(resolved)
	if err != nil {
		info.Unverified = true
		info.Reason = fmt.Sprintf("cannot read Go build information: %v", err)
		return info, nil
	}
	if !isAxisBuildInfo(bi) {
		info.Reason = "Go binary is not " + axisModulePath
		return info, nil
	}
	info.IsAxis = true
	info.Build = inspectBuild(bi)
	info.Version = versionFromBuildInfo(bi)
	if info.Version == "" {
		info.Reason = "AXIS binary but version metadata unavailable"
	}
	return info, nil
}

func isAxisBuildInfo(bi *buildinfo.BuildInfo) bool {
	if bi == nil {
		return false
	}
	// Exact module identity only — reject axis-tools and path-injection lookalikes.
	if bi.Main.Path == axisModulePath {
		return true
	}
	switch bi.Path {
	case axisModulePath, axisModulePath + "/cmd/axis":
		return true
	default:
		return false
	}
}

func versionFromBuildInfo(bi *buildinfo.BuildInfo) string {
	if bi == nil {
		return ""
	}
	// Prefer explicit -X ldflags when present (release/dev tooling may set them).
	for _, s := range bi.Settings {
		if s.Key == "-X" {
			// format: path.var=value
			if v := parseLdflagVersion(s.Value); v != "" {
				return v
			}
		}
	}
	// go install / module builds often stamp Main.Version (e.g. v0.14.4).
	if v := strings.TrimSpace(bi.Main.Version); v != "" && v != "(devel)" {
		return strings.TrimPrefix(v, "v")
	}
	return ""
}

func parseLdflagVersion(value string) string {
	// Accept:
	//   github.com/toasterbook88/axis/internal/buildinfo.Version=0.14.4
	//   github.com/toasterbook88/axis/cmd/axis.Version=0.14.4
	parts := strings.SplitN(value, "=", 2)
	if len(parts) != 2 {
		return ""
	}
	key, val := parts[0], strings.TrimSpace(parts[1])
	if !strings.HasSuffix(key, ".Version") && !strings.HasSuffix(key, ".version") {
		return ""
	}
	if !strings.Contains(key, "toasterbook88/axis") && !strings.Contains(key, "buildinfo") {
		// Still allow generic main.Version for this repo's builds.
		if !strings.HasSuffix(key, "/cmd/axis.Version") {
			return ""
		}
	}
	val = strings.TrimPrefix(val, "v")
	if val == "" || val == "(devel)" {
		return ""
	}
	return val
}

func packageManagerForPath(path string) (string, bool) {
	p := filepath.ToSlash(path)
	switch {
	case strings.Contains(p, "/nix/store/"), strings.HasPrefix(p, "/run/current-system/"):
		return "nix", true
	case strings.Contains(p, "/Cellar/"), strings.Contains(p, "/opt/homebrew/"), strings.Contains(p, "/linuxbrew/"):
		return "homebrew", true
	case strings.Contains(p, "/var/lib/flatpak/"):
		return "flatpak", true
	case strings.Contains(p, "/snap/"):
		return "snap", true
	default:
		return "", false
	}
}

func fetchLatestRelease() (*ghRelease, error) {
	apiURL := fmt.Sprintf("%s/repos/%s/%s/releases/latest", updateAPIBase, updateOwner, updateRepo)
	resp, err := updateGetFunc(apiURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned %d", resp.StatusCode)
	}
	var rel ghRelease
	if err := readIdentityJSON(resp.Body, &rel); err != nil {
		return nil, err
	}
	if !validReleaseTag(rel.TagName) {
		return nil, fmt.Errorf("invalid latest release tag")
	}
	return &rel, nil
}

// downloadReleaseBinary downloads and extracts the axis binary from a release.
func downloadReleaseBinary(cmd *cobra.Command, rel *ghRelease, version string) ([]byte, error) {
	out := cmd.OutOrStdout()
	goos := runtime.GOOS
	goarch := runtime.GOARCH
	archiveName := fmt.Sprintf("axis_%s_%s_%s.tar.gz", version, goos, goarch)

	var archiveURL, checksumURL, apiDigest string
	for _, a := range rel.Assets {
		switch a.Name {
		case archiveName:
			archiveURL = a.BrowserDownloadURL
			apiDigest = a.Digest
		case "checksums.txt":
			checksumURL = a.BrowserDownloadURL
		}
	}
	if archiveURL == "" {
		return nil, fmt.Errorf("no release asset found for %s/%s (expected %s)", goos, goarch, archiveName)
	}

	fmt.Fprintf(out, "Downloading %s...\n", archiveName)
	archiveData, err := downloadBytes(archiveURL)
	if err != nil {
		return nil, fmt.Errorf("downloading release: %w", err)
	}

	// SHA256 of the archive for the API digest check. verifyChecksum hashes
	// the same bytes itself (one extra in-memory pass) so the checksums.txt
	// path proves its hash is derived from the archive rather than trusting a
	// caller-supplied string. The API digest and checksums.txt are independent
	// sources, so when both exist they must both match.
	sum := sha256.Sum256(archiveData)
	got := hex.EncodeToString(sum[:])

	verified := false

	if api := strings.TrimPrefix(apiDigest, "sha256:"); api != "" && strings.HasPrefix(apiDigest, "sha256:") {
		if api != got {
			return nil, fmt.Errorf("GitHub API digest mismatch for %s: expected %s got %s", archiveName, api, got)
		}
		verified = true
	}

	if checksumURL != "" {
		if err := verifyChecksum(archiveData, archiveName, checksumURL); err != nil {
			return nil, fmt.Errorf("checksum verification failed: %w", err)
		}
		verified = true
	}

	if !verified {
		// Fail closed: without checksums.txt and without a sha256 API digest
		// there is nothing to verify against, so the update aborts before
		// anything is replaced.
		return nil, fmt.Errorf("no checksum available for %s: release has neither checksums.txt nor a sha256 API digest; refusing to install unverified binary", archiveName)
	}

	fmt.Fprintf(out, "Checksum verified.\n")

	binary, err := extractBinary(archiveData, "axis")
	if err != nil {
		return nil, fmt.Errorf("extracting binary: %w", err)
	}
	return binary, nil
}

func installRelease(cmd *cobra.Command, rel *ghRelease, latest string, targets []string, selfPath string, tags releaseTags, noRestart bool, errOut, out io.Writer) error {
	if rel.TagName != "v"+latest || tags[latest] == "" {
		return fmt.Errorf("cannot verify latest release tag, refusing to update")
	}
	// Validate every target before downloading.
	type selectedPath struct {
		target   string
		original installInfo
	}
	type planned struct {
		paths  []selectedPath
		file   os.FileInfo
		digest [sha256.Size]byte
		// replacePath is the regular file written by replaceExecutable.
		replacePath string
		// label is the user-facing path (symlink path when applicable).
		label   string
		version string
	}
	var plan []planned
	// blocked holds targets that are valid AXIS installs but not writable by the
	// current user; they drive the elevation hint instead of a silent skip.
	var blocked []string
	seenReplace := map[string]int{}

	// A managed spelling protects the destination even if an unmanaged
	// spelling comes first. Gather the entire selection before deciding.
	selected := make([]selectedPath, 0, len(targets))
	owners := make(map[string]string)
	for _, target := range targets {
		info, err := inspectBinary(target)
		if err != nil {
			return fmt.Errorf("refusing update of %s: %w", target, err)
		}
		if info.ManagedBy != "" && info.Resolved != "" {
			owners[info.Resolved] = info.ManagedBy
		}
		selected = append(selected, selectedPath{target, info})
	}
	for _, item := range selected {
		target, info := item.target, item.original
		if mgr := orDefault(info.ManagedBy, owners[info.Resolved]); mgr != "" {
			fmt.Fprintf(out, "Skipped (managed by %s): %s\n", mgr, info.Path)
			continue
		}
		if !info.IsAxis {
			reason := orDefault(info.Reason, "not an AXIS binary")
			if info.Unverified || len(targets) == 1 || sameFile(target, selfPath) {
				return fmt.Errorf("refusing update of %s: %s", target, reason)
			}
			fmt.Fprintf(errOut, "warning: skipping %s: %s\n", target, reason)
			continue
		}

		// An unreadable version or a private revision is never implicit
		// authority to overwrite a build, even with an explicit --path.
		relation, cmpErr := compareReleaseVersions(info.Version, latest)
		if cmpErr != nil {
			return fmt.Errorf("refusing update of %s: unverified version", info.Path)
		}
		if relation > 0 {
			fmt.Fprintf(out, "Skipped (newer than release v%s): %s is v%s\n", latest, info.Path, info.Version)
			continue
		}
		if why := tags.checkFile(info, selfPath); why != "" {
			if relation == 0 {
				fmt.Fprintf(out, "Protected: %s (%s). Version alone cannot establish release identity.\n", info.Path, why)
				continue
			}
			return fmt.Errorf("refusing update of %s: %s. Preserve this build and review local changes", info.Path, why)
		}
		if relation == 0 {
			if tags.sameRelease(info.Version, latest) {
				fmt.Fprintf(out, "Already current: %s (v%s)\n", info.Path, info.Version)
			} else {
				fmt.Fprintf(out, "Skipped: %s (v%s) has the same version precedence but a different release revision.\n", info.Path, info.Version)
			}
			continue
		}
		replacePath := info.Resolved
		if replacePath == "" || (info.IsSymlink && replacePath == info.Path) {
			return fmt.Errorf("refusing update of %s: unresolved destination", info.Path)
		}
		if mgr, ok := packageManagerForPath(replacePath); ok {
			fmt.Fprintf(out, "Skipped (managed by %s): %s\n", mgr, info.Path)
			continue
		}
		label := info.Path
		if replacePath != info.Path {
			label = fmt.Sprintf("%s → %s", info.Path, replacePath)
			fmt.Fprintf(out, "Symlink install: will update target %s (keeping link %s)\n", replacePath, info.Path)
		}

		// Deduplicate only writes. Every selected alias can be
		// redirected independently during the download.
		if index, ok := seenReplace[replacePath]; ok {
			plan[index].paths = append(plan[index].paths, item)
			fmt.Fprintf(out, "Already planned (alias): %s\n", label)
			continue
		}

		// Writability preflight: fail here, before spending a download, rather
		// than at the final rename.
		if err := ensureWritableTarget(replacePath); err != nil {
			blocked = append(blocked, replacePath)
			fmt.Fprintf(errOut, "warning: skipping %s: not writable by the current user\n", label)
			continue
		}

		file, err := os.Lstat(replacePath)
		if err != nil || !file.Mode().IsRegular() {
			return fmt.Errorf("refusing update: destination unavailable at %s", replacePath)
		}
		digest, ok := installationDigest(replacePath, file)
		if !ok {
			return fmt.Errorf("refusing update: cannot confirm installation at %s", replacePath)
		}
		seenReplace[replacePath] = len(plan)
		plan = append(plan, planned{file: file, digest: digest, replacePath: replacePath, label: label, version: info.Version, paths: []selectedPath{item}})
	}

	if len(plan) == 0 {
		if len(blocked) > 0 {
			return fmt.Errorf("no writable axis install to update; %s is owned by another user.\nRe-run with elevated rights:\n    %s",
				blocked[0], elevationHint(blocked[0]))
		}
		fmt.Fprintf(out, "Nothing to update.\n")
		return nil
	}

	binary, err := downloadReleaseBinary(cmd, rel, latest)
	if err != nil {
		return err
	}

	if why := archiveUpdateBuild(binary).refusal(latest, tags); why != "" {
		return fmt.Errorf("refusing release binary: %s", why)
	}
	// Reinspect every original path before the first write. A moved link
	// or a replacement during the download invalidates the batch.
	for _, p := range plan {
		for _, path := range p.paths {
			now, err := inspectBinary(path.target)
			if err != nil || now != path.original || tags.checkFile(now, selfPath) != "" {
				return fmt.Errorf("refusing update: installation changed at %s", path.target)
			}
		}
		if digest, ok := installationDigest(p.replacePath, p.file); !ok || digest != p.digest {
			return fmt.Errorf("refusing update: installation changed at %s", p.replacePath)
		}
	}

	fmt.Fprintf(out, "Updating %d install(s)...\n", len(plan))
	updated := 0
	failed := 0
	installed := newInstalledUpdate(binary, tags)
	for _, p := range plan {
		if err := installReplaceExecutable(p.replacePath, binary); err != nil {
			failed++
			fmt.Fprintf(errOut, "warning: could not update %s: %v\n", p.label, err)
			continue
		}
		updated++
		if !noRestart && !installed.record(p.replacePath) {
			fmt.Fprintln(errOut, "Replacement identity unavailable, excluding this file from automatic restart.")
		}
		from := p.version
		if from == "" {
			from = "unknown"
		}
		fmt.Fprintf(out, "Updated: %s (v%s → v%s)\n", p.label, from, latest)
	}
	if updated == 0 {
		return fmt.Errorf("failed to update any axis binary (%d target(s), %d error(s))", len(plan), failed)
	}
	if failed > 0 {
		fmt.Fprintf(errOut, "warning: updated %d install(s); %d failed (often permissions on /usr/local/bin — re-run with elevated rights for system paths)\n", updated, failed)
	}
	if len(blocked) > 0 {
		fmt.Fprintf(errOut, "warning: %d install(s) skipped as not writable:\n", len(blocked))
		for _, b := range blocked {
			fmt.Fprintf(errOut, "    %s\n", b)
		}
		fmt.Fprintf(errOut, "Re-run with elevated rights to update them:\n    %s\n", elevationHint(blocked[0]))
	}

	// Restart the daemon after a successful update, unless --no-restart.
	if updated > 0 && !noRestart {
		fmt.Fprintf(out, "Restarting daemon...\n")
		// Only paths that were actually replaced: a failed service binary
		// must not be restarted as if it were new.
		if err := restartAfterUpdate(cmd.Context(), api.DefaultAddr(), installed, latest, out); err != nil {
			return fmt.Errorf("update succeeded but daemon restart failed: %w", err)
		}
	}
	return nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// safeGet performs an HTTPS GET restricted to allowed GitHub domains. Every
// redirect hop is validated against the same allowlist by the client's
// CheckRedirect; a redirect to any other host or a non-HTTPS scheme is refused.
func safeGet(rawURL string) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", redactURLError(err))
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("only HTTPS downloads are permitted (got %q)", u.Scheme)
	}
	if !isAllowedUpdateHost(u.Host) {
		return nil, fmt.Errorf("host %q is not an allowed GitHub domain", u.Host)
	}
	resp, err := newUpdateHTTPClient(nil).Get(rawURL) //nolint:noctx
	if err != nil {
		return nil, redactURLError(err)
	}
	return resp, nil
}

// redactURLError rebuilds a *url.Error with the host only. http.Client wraps
// redirect-policy and transport failures in *url.Error, whose message carries
// the full request URL, so a signed CDN query (?token=...) would otherwise reach
// updater output. Nested *url.Error values are redacted too.
func redactURLError(err error) error {
	ue, ok := err.(*url.Error)
	if !ok {
		return err
	}
	host := "update server"
	if u, perr := url.Parse(ue.URL); perr == nil && u.Host != "" {
		host = u.Host
	}
	return &url.Error{Op: ue.Op, URL: host, Err: redactURLError(ue.Err)}
}

func downloadBytes(rawURL string) ([]byte, error) {
	resp, err := updateGetFunc(rawURL)
	if err != nil {
		return nil, redactURLError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Name the host that actually answered (after redirects), never the
		// path or signed query.
		host := "update server"
		if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Host != "" {
			host = resp.Request.URL.Host
		} else if u, perr := url.Parse(rawURL); perr == nil && u.Host != "" {
			host = u.Host
		}
		return nil, fmt.Errorf("download from %s returned HTTP %d", host, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func verifyChecksum(data []byte, archiveName, checksumURL string) error {
	csData, err := downloadBytes(checksumURL)
	if err != nil {
		return fmt.Errorf("downloading checksums.txt: %w", err)
	}
	sum := sha256.Sum256(data)
	return checkChecksumData(string(csData), hex.EncodeToString(sum[:]), archiveName)
}

func checkChecksumData(csData, got, archiveName string) error {
	for line := range strings.SplitSeq(csData, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == archiveName {
			if fields[0] != got {
				return fmt.Errorf("expected %s got %s", fields[0], got)
			}
			return nil
		}
	}
	return fmt.Errorf("no checksum entry for %s in checksums.txt", archiveName)
}

func extractBinary(archiveData []byte, name string) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(archiveData))
	if err != nil {
		return nil, fmt.Errorf("reading gzip: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading tar: %w", err)
		}
		if filepath.Base(hdr.Name) == name {
			const maxBinarySize = 128 << 20 // 128 MiB sanity cap
			return io.ReadAll(io.LimitReader(tr, maxBinarySize))
		}
	}
	return nil, fmt.Errorf("binary %q not found in archive", name)
}

// ensureWritableTarget reports whether replaceExecutable could write to target.
//
// It performs the same operation replaceExecutable does (create a temp file in
// the destination directory) rather than inspecting mode bits, because mode
// bits lie: read-only mounts, NFS root-squash, and ACLs all permit a passing
// permission check followed by a failing write. The probe file is removed
// immediately.
//
// This runs before the release is downloaded so that a privileged destination
// fails in under a second with an actionable message, instead of after a
// multi-megabyte download.
func ensureWritableTarget(target string) error {
	dir := filepath.Dir(target)
	probe, err := os.CreateTemp(dir, ".axis-perm-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	probe.Close()
	os.Remove(name)
	return nil
}

// elevationHint returns the command that would grant write access to target.
func elevationHint(target string) string {
	self, err := os.Executable()
	if err != nil || self == "" {
		self = "axis"
	}
	return fmt.Sprintf("sudo %s update --path %s", self, target)
}

// installReplaceExecutable is the per-target replace step used by
// installRelease. It is a var so tests can fail one target.
var installReplaceExecutable = replaceExecutable

// writeExecutableAtomic is the durable write replaceExecutable delegates to.
// It is a var so tests can confirm the delegation.
var writeExecutableAtomic = persist.WriteFileAtomic

// replaceExecutable replaces target with data, mode 0755. persist.WriteFileAtomic
// writes a temp file in the same directory, fsyncs it, renames it over target
// and fsyncs the directory, so a crash or power loss right after an update
// leaves either the old binary or the complete new one, never a truncated file.
func replaceExecutable(target string, data []byte) error {
	return writeExecutableAtomic(target, data, 0o755)
}
