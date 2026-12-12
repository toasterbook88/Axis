//go:build linux

package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/toasterbook88/axis/internal/safety"
	"golang.org/x/sys/unix"
)

const networkRuntimeDirectory = "/run/axis-network-guards"
const networkSnapshotDirectory = "/var/lib/axis-network-guard-workers"

type networkRootRecord struct {
	Plan           NetworkPlan `json:"plan"`
	Marker         string      `json:"marker"`
	Deadline       time.Time   `json:"deadline"`
	Phase          string      `json:"phase"`
	SnapshotDigest string      `json:"snapshot_digest"`
}

// All platform effects enter through this object; lifecycle tests use private
// directories and command fakes, never host services or packet filtering.
type networkWorker struct {
	directory         string
	snapshotDirectory string
	now               func() time.Time
	execute           func(context.Context, string, []string, []byte, *os.File) ([]byte, error)
	addresses         func() ([]net.Addr, error)
	identity          func() (string, string, error)
	netns             func() (string, string, error)
	executable        func() (string, error)
	trusted           func(string) error
	write             func(string, networkRootRecord) error
	create            func(string, networkRootRecord) error
	uid               int
	caller            int
	private           func(string, bool) error
	tool              func(string) (string, error)
	lock              *os.File
}

func networkTrustedTool(name string) (string, error) {
	switch name {
	case "nft", "systemctl", "systemd-run", "sudo":
	default:
		return "", errors.New("unknown privileged tool")
	}
	for _, dir := range []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin", "/run/current-system/sw/bin"} {
		path, err := filepath.EvalSymlinks(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if err = networkTrustedExecutable(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("trusted %s executable unavailable", name)
}

func networkTrustedExecutable(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return errors.New("worker executable is not executable regular file")
	}
	for p := resolved; ; p = filepath.Dir(p) {
		info, err = os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("untrusted worker path: %s", p)
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	return nil
}

func networkNamespaceIDs() (string, string, error) {
	selfNS, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		return "", "", err
	}
	initNS, err := os.Readlink("/proc/1/ns/net")
	if err != nil {
		return "", "", err
	}
	return selfNS, initNS, nil
}

// RunNetworkWorker is the root-only fixed-operation backend. Caller observations
// are never accepted here and this function never reports verified-runtime.
func RunNetworkWorker(ctx context.Context, req NetworkWorkerRequest) (NetworkWorkerResult, error) {
	w := networkWorker{directory: networkRuntimeDirectory, snapshotDirectory: networkSnapshotDirectory, now: time.Now, execute: networkExecute, identity: NetworkHostIdentity, netns: networkNamespaceIDs, executable: os.Executable, trusted: networkTrustedExecutable, write: networkWriteRecord, create: networkCreateRecord, uid: os.Geteuid(), caller: 0, private: networkPrivate, tool: networkTrustedTool, addresses: net.InterfaceAddrs}
	if value, ok := os.LookupEnv("SUDO_UID"); ok {
		uid, err := strconv.Atoi(value)
		if err != nil || uid < 0 {
			return NetworkWorkerResult{}, errors.New("invalid SUDO_UID")
		}
		w.caller = uid
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return w.run(ctx, req)
}

func networkPrivate(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	mode := os.FileMode(0600)
	if directory {
		mode = 0700
	}
	if !ok || st.Uid != 0 || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != mode || info.IsDir() != directory {
		return fmt.Errorf("unsafe root runtime object: %s", path)
	}
	if !directory && !info.Mode().IsRegular() {
		return errors.New("runtime object is not regular")
	}
	return nil
}
func networkWriteRecord(path string, record networkRootRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".record-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	return networkSyncDir(path)
}

// networkCreateRecord publishes a new record without replacing one that already
// exists. Rename would let two ports consume the same plan ID.
func networkCreateRecord(path string, record networkRootRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".record-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Link(name, path); err != nil {
		return err
	}
	return networkSyncDir(path)
}

func networkSyncDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func (w *networkWorker) path(id string) string { return filepath.Join(w.directory, id+".json") }
func (w *networkWorker) snapshot(id string) string {
	return filepath.Join(w.snapshotDirectory, id, "axis")
}
func networkTable(id string) string      { return "axis_guard_" + id }
func networkUnit(id, kind string) string { return "axis-network-guard-" + id + "-" + kind }
func (w *networkWorker) command(ctx context.Context, name string, args []string, input []byte, mutation bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var lock *os.File
	if mutation {
		lock = w.lock
	}
	path, err := w.tool(name)
	if err != nil {
		return nil, err
	}
	return w.execute(ctx, path, args, input, lock)
}
func (w *networkWorker) read(id string) (networkRootRecord, error) {
	var r networkRootRecord
	path := w.path(id)
	if err := w.private(path, false); err != nil {
		return r, err
	}
	f, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(&r); err != nil {
		return r, err
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return r, errors.New("trailing root record")
	}
	if r.Marker != "axis-network-guard:"+r.Plan.ID+":"+r.Plan.Digest {
		return r, errors.New("invalid accepted ownership marker")
	}
	switch r.Phase {
	case "prepared", "applied-pending-verification", "retained", "rolled-back", "rollback-failed":
	default:
		return r, errors.New("invalid accepted lifecycle phase")
	}
	if r.Deadline.IsZero() || len(r.SnapshotDigest) != 64 {
		return r, errors.New("invalid accepted recovery record")
	}
	return r, nil
}
func (w *networkWorker) acquire(ctx context.Context, port int, timer bool) error {
	path := filepath.Join(w.directory, "port-"+strconv.Itoa(port)+".lock")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	if err = w.private(path, false); err != nil {
		f.Close()
		return err
	}
	deadline := w.now().Add(20 * time.Second)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			w.lock = f
			return nil
		}
		if !timer || !errors.Is(err, unix.EWOULDBLOCK) || !w.now().Before(deadline) {
			f.Close()
			return fmt.Errorf("network port busy: %w", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
func (w *networkWorker) run(ctx context.Context, req NetworkWorkerRequest) (result NetworkWorkerResult, err error) {
	result = NetworkWorkerResult{ID: req.ID, RuntimeOnly: true}
	defer func() {
		if err != nil {
			result.Error = err.Error()
		}
	}()
	if w.uid != 0 {
		return result, errors.New("network worker requires root")
	}
	if !networkIDPattern.MatchString(req.ID) {
		return result, errors.New("invalid plan ID")
	}
	if req.Operation != "apply" && req.Operation != "inspect" && req.Operation != "keep" && req.Operation != "rollback" {
		return result, errors.New("invalid worker operation")
	}
	if req.Timer && (w.caller != 0 || req.Operation != "rollback" || req.Plan != nil || req.Confirm != "") {
		return result, errors.New("invalid timer request")
	}
	executable, err := w.executable()
	if err != nil {
		return result, err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return result, err
	}
	if err = w.trusted(executable); err != nil {
		return result, err
	}
	if err = os.Mkdir(w.directory, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return result, err
	}
	if err = w.private(w.directory, true); err != nil {
		return result, err
	}
	var r networkRootRecord
	if req.Operation == "apply" {
		if req.Plan == nil {
			return result, errors.New("apply requires plan")
		}
		r.Plan = *req.Plan
		if err = ValidateNetworkPlan(r.Plan, w.now(), true); err != nil {
			return result, err
		}
		if r.Plan.ID != req.ID || r.Plan.UID != w.caller {
			return result, errors.New("plan ID or submitting UID mismatch")
		}
		addresses, e := w.addresses()
		if e != nil {
			return result, e
		}
		assigned := map[string]bool{}
		for _, address := range addresses {
			ip, _, e := net.ParseCIDR(address.String())
			if e == nil {
				assigned[ip.String()] = true
			}
		}
		for _, target := range r.Plan.Targets {
			if !assigned[net.ParseIP(target).String()] {
				return result, errors.New("target no longer assigned to this host")
			}
		}

	} else {
		r, err = w.read(req.ID)
		if err != nil {
			return result, err
		}
		if err = ValidateNetworkPlan(r.Plan, w.now(), false); err != nil {
			return result, err
		}
		if r.Plan.ID != req.ID || (!req.Timer && w.caller != 0 && w.caller != r.Plan.UID) {
			return result, errors.New("accepted plan authorization mismatch")
		}
		if req.Plan != nil {
			if err = ValidateNetworkPlan(*req.Plan, w.now(), false); err != nil {
				return result, err
			}
			if req.Plan.ID != req.ID || req.Plan.Digest != r.Plan.Digest {
				return result, errors.New("replacement plan refused")
			}
		}
	}
	hostname, boot, err := w.identity()
	if err != nil {
		return result, err
	}
	// Apply binds the plan to the hostname it observed. Later inspect, keep, and
	// rollback of that accepted record use the boot ID: keep has already
	// disarmed the timer, and a hostname change must not leave the drop rule
	// installed until reboot.
	if boot != r.Plan.BootID || (req.Operation == "apply" && hostname != r.Plan.Hostname) {
		return result, errors.New("foreign host or boot")
	}
	selfNS, initNS, err := w.netns()
	if err != nil {
		return result, err
	}
	if selfNS == "" || initNS == "" || selfNS != initNS {
		return result, errors.New("worker network namespace differs from system manager")
	}
	if !req.Timer && req.Confirm != r.Plan.Digest {
		return result, errors.New("exact plan digest approval required")
	}
	result.Digest = r.Plan.Digest
	if err = w.acquire(ctx, r.Plan.Port, req.Timer); err != nil {
		return result, err
	}
	defer w.lock.Close()
	// Re-read after acquiring the lock: keep and expiry must serialize on the
	// current phase, rather than a record read before another operation commits.
	if req.Operation != "apply" {
		r, err = w.read(req.ID)
		if err != nil {
			return result, err
		}
		if err = w.validateSnapshot(r); err != nil {
			return result, err
		}
	}
	if req.Operation == "inspect" {
		return w.observe(ctx, r)
	}
	if req.Operation == "apply" {
		return w.apply(ctx, r, executable)
	}
	if req.Operation == "rollback" {
		return w.rollback(ctx, r, !req.Timer)
	}
	return w.keep(ctx, r)
}
func (w *networkWorker) validateSnapshot(r networkRootRecord) error {
	path := w.snapshot(r.Plan.ID)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && (r.Phase == "prepared" || r.Phase == "rolled-back") {
		return nil
	}
	if err := w.private(filepath.Dir(path), true); err != nil {
		return err
	}
	if err := w.trusted(path); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != r.SnapshotDigest {
		return errors.New("worker snapshot changed")
	}
	return nil
}
func (w *networkWorker) persistPrepared(r *networkRootRecord, executable string) error {
	data, err := os.ReadFile(executable)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	existing, err := w.read(r.Plan.ID)
	if err == nil {
		if existing.Phase != "prepared" || existing.Plan.Digest != r.Plan.Digest || existing.SnapshotDigest != digest {
			return errors.New("plan ID already consumed")
		}
		r.SnapshotDigest = digest
		return w.write(w.path(r.Plan.ID), *r)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r.SnapshotDigest = digest
	create := w.create
	if create == nil {
		create = networkCreateRecord
	}
	err = create(w.path(r.Plan.ID), *r)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	existing, err = w.read(r.Plan.ID)
	if err != nil {
		return err
	}
	if existing.Phase != "prepared" || existing.Plan.Digest != r.Plan.Digest || existing.SnapshotDigest != digest {
		return errors.New("plan ID already consumed")
	}
	return w.write(w.path(r.Plan.ID), *r)
}
func (w *networkWorker) prepareSnapshotRoot() error {
	if !filepath.IsAbs(w.snapshotDirectory) || filepath.Clean(w.snapshotDirectory) == filepath.Clean(w.directory) {
		return errors.New("separate absolute executable snapshot directory required")
	}
	if err := os.Mkdir(w.snapshotDirectory, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := w.private(w.snapshotDirectory, true); err != nil {
		return err
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(w.snapshotDirectory, &fs); err != nil {
		return err
	}
	if fs.Flags&unix.ST_NOEXEC != 0 {
		return errors.New("executable snapshot filesystem is noexec")
	}
	return nil
}
func (w *networkWorker) copySnapshot(r *networkRootRecord, executable string) error {
	if err := w.prepareSnapshotRoot(); err != nil {
		return err
	}
	dir := filepath.Dir(w.snapshot(r.Plan.ID))
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	encoded := hex.EncodeToString(digest[:])
	if r.SnapshotDigest == "" {
		r.SnapshotDigest = encoded
	} else if r.SnapshotDigest != encoded {
		return errors.New("executable snapshot digest mismatch")
	}
	dest := w.snapshot(r.Plan.ID)
	if existing, readErr := os.ReadFile(dest); readErr == nil {
		sum := sha256.Sum256(existing)
		if hex.EncodeToString(sum[:]) == encoded {
			return w.trusted(dest)
		}
		if err = os.Remove(dest); err != nil {
			return err
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = w.trusted(w.snapshot(r.Plan.ID))
	}
	return err
}
func (w *networkWorker) unitState(ctx context.Context, unit string) (loaded, active bool, err error) {
	data, err := w.command(ctx, "systemctl", []string{"show", unit, "--property=LoadState,ActiveState", "--no-pager"}, nil, false)
	if err != nil {
		return false, false, err
	}
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		pair := strings.SplitN(line, "=", 2)
		if len(pair) == 2 {
			values[pair[0]] = pair[1]
		}
	}
	if values["LoadState"] == "" || values["ActiveState"] == "" {
		return false, false, errors.New("ambiguous systemd state")
	}
	switch values["ActiveState"] {
	case "inactive", "failed":
		active = false
	case "active", "activating", "reloading", "deactivating":
		active = true
	default:
		return false, false, errors.New("unknown systemd state")
	}
	return values["LoadState"] != "not-found", active, nil
}
func (w *networkWorker) timerActive(ctx context.Context, id, kind string) (bool, error) {
	_, t, e := w.unitState(ctx, networkUnit(id, kind)+".timer")
	if e != nil {
		return false, e
	}
	_, s, e := w.unitState(ctx, networkUnit(id, kind)+".service")
	return t || s, e
}

// A failing timer rollback retries every RestartSec. systemd's default start
// limit (5 starts per 10s) is never reached at a 5s interval, so a permanent
// failure would restart until reboot. Bound it: at most networkRollbackRetryBurst
// starts within networkRollbackRetryWindow, which still covers a short-lived
// competing operation holding the port lock.
const (
	networkRollbackRetryWindow = "120s"
	networkRollbackRetryBurst  = "6"
)

func (w *networkWorker) arm(ctx context.Context, r networkRootRecord, kind string, seconds int) error {
	name := networkUnit(r.Plan.ID, kind)
	for _, suffix := range []string{".timer", ".service"} {
		loaded, _, err := w.unitState(ctx, name+suffix)
		if err != nil {
			return err
		}
		if loaded {
			return errors.New("rollback unit already exists")
		}
	}
	_, err := w.command(ctx, "systemd-run", []string{"--quiet", "--unit=" + name, "--on-active=" + strconv.Itoa(seconds) + "s", "--timer-property=AccuracySec=1s", "--property=Restart=on-failure", "--property=RestartSec=5s", "--property=StartLimitIntervalSec=" + networkRollbackRetryWindow, "--property=StartLimitBurst=" + networkRollbackRetryBurst, "--", w.snapshot(r.Plan.ID), "network", "_worker", "--operation", "rollback", "--id", r.Plan.ID, "--timer"}, nil, false)
	if err != nil {
		return err
	}
	active, err := w.timerActive(ctx, r.Plan.ID, kind)
	if err != nil {
		return err
	}
	if !active {
		return errors.New("rollback timer not active")
	}
	return nil
}
func (w *networkWorker) disarm(ctx context.Context, id, kind string) error {
	name := networkUnit(id, kind)
	// Kill a service blocked on our lock before bounded stop; never wait for it
	// to acquire the lock that this transaction holds.
	_, serviceActive, err := w.unitState(ctx, name+".service")
	if err != nil {
		return err
	}
	if serviceActive {
		if _, err = w.command(ctx, "systemctl", []string{"kill", "--kill-whom=all", "--signal=KILL", name + ".service"}, nil, false); err != nil {
			return err
		}
	}
	for _, suffix := range []string{".timer", ".service"} {
		loaded, _, e := w.unitState(ctx, name+suffix)
		if e != nil {
			return e
		}
		if loaded {
			if _, e = w.command(ctx, "systemctl", []string{"stop", name + suffix}, nil, false); e != nil {
				return e
			}
		}
	}
	active, err := w.timerActive(ctx, id, kind)
	if err != nil {
		return err
	}
	if active {
		return errors.New("rollback unit can still execute")
	}
	return nil
}

func networkRule(port int) []any {
	return []any{
		map[string]any{"match": map[string]any{"op": "==", "left": map[string]any{"fib": map[string]any{"result": "type", "flags": []any{"daddr"}}}, "right": "local"}},
		map[string]any{"match": map[string]any{"op": "==", "left": map[string]any{"payload": map[string]any{"protocol": "tcp", "field": "dport"}}, "right": float64(port)}},
		map[string]any{"match": map[string]any{"op": "!=", "left": map[string]any{"meta": map[string]any{"key": "iifname"}}, "right": "lo"}},
		map[string]any{"counter": nil}, map[string]any{"drop": nil},
	}
}
func networkNFTBatch(r networkRootRecord) []byte {
	table := networkTable(r.Plan.ID)
	return []byte(fmt.Sprintf("create table inet %s { comment %q; }\nadd chain inet %s ingress { type filter hook prerouting priority -310; policy accept; }\nadd rule inet %s ingress fib daddr type local tcp dport %d iifname != \"lo\" counter drop\n", table, r.Marker, table, table, r.Plan.Port))
}

// kernel separates ownership from exactness: drift in an owned table may be
// removed, whereas a same-name replacement lacking our marker may never be.
func (w *networkWorker) kernel(ctx context.Context, r networkRootRecord) (present, owned, exact bool, err error) {
	data, err := w.command(ctx, "nft", []string{"--json", "list", "tables"}, nil, false)
	if err != nil {
		return false, false, false, err
	}
	var listing struct {
		NFTables []map[string]json.RawMessage `json:"nftables"`
	}
	if err = json.Unmarshal(data, &listing); err != nil {
		return false, false, false, err
	}
	for _, entry := range listing.NFTables {
		raw, ok := entry["table"]
		if !ok {
			continue
		}
		var table struct{ Family, Name string }
		if err = json.Unmarshal(raw, &table); err != nil {
			return false, false, false, err
		}
		if table.Family == "inet" && table.Name == networkTable(r.Plan.ID) {
			present = true
		}
	}
	if !present {
		return false, false, false, nil
	}
	data, err = w.command(ctx, "nft", []string{"--json", "list", "table", "inet", networkTable(r.Plan.ID)}, nil, false)
	if err != nil {
		return true, false, false, err
	}
	// Decode into a fresh value: encoding/json reuses existing map elements, so
	// stale entries from the `list tables` result would merge into these objects.
	listing.NFTables = nil
	if err = json.Unmarshal(data, &listing); err != nil {
		return true, false, false, err
	}
	tables, chains, rules := 0, 0, 0
	valid := true
	for _, entry := range listing.NFTables {
		for kind, raw := range entry {
			if kind == "metainfo" {
				continue
			}
			var object map[string]any
			if err = json.Unmarshal(raw, &object); err != nil {
				return true, false, false, err
			}
			switch kind {
			case "table":
				tables++
				owned = object["family"] == "inet" && object["name"] == networkTable(r.Plan.ID) && object["comment"] == r.Marker
				for key := range object {
					if key != "family" && key != "name" && key != "comment" && key != "handle" {
						valid = false
					}
				}
			case "chain":
				chains++
				if object["family"] != "inet" || object["table"] != networkTable(r.Plan.ID) || object["name"] != "ingress" || object["type"] != "filter" || object["hook"] != "prerouting" || object["prio"] != float64(-310) || object["policy"] != "accept" {
					valid = false
				}
				for key := range object {
					if key != "family" && key != "table" && key != "name" && key != "type" && key != "hook" && key != "prio" && key != "policy" && key != "handle" {
						valid = false
					}
				}
			case "rule":
				rules++
				if object["family"] != "inet" || object["table"] != networkTable(r.Plan.ID) || object["chain"] != "ingress" {
					valid = false
				}
				expressions, ok := object["expr"].([]any)
				if !ok {
					valid = false
					continue
				}
				for _, expression := range expressions {
					m, ok := expression.(map[string]any)
					if !ok {
						valid = false
						continue
					}
					if _, ok = m["counter"]; ok && len(m) == 1 {
						m["counter"] = nil
					}
				}
				if !reflect.DeepEqual(expressions, networkRule(r.Plan.Port)) {
					valid = false
				}
				for key := range object {
					if key != "family" && key != "table" && key != "chain" && key != "expr" && key != "handle" {
						valid = false
					}
				}
			default:
				valid = false
			}
		}
	}
	if tables != 1 {
		owned = false
	}
	return true, owned, owned && valid && chains == 1 && rules == 1, nil
}
func (w *networkWorker) observe(ctx context.Context, r networkRootRecord) (NetworkWorkerResult, error) {
	result := NetworkWorkerResult{ID: r.Plan.ID, Digest: r.Plan.Digest, State: r.Phase, RuntimeOnly: true}
	present, owned, exact, err := w.kernel(ctx, r)
	if err != nil {
		return result, err
	}
	result.TablePresent = networkBool(present)
	result.RuleExact = exact
	if present && !owned {
		return result, errors.New("table ownership marker mismatch")
	}
	result.TimerActive, err = w.timerActive(ctx, r.Plan.ID, "rollback")
	if err != nil {
		return result, err
	}
	for _, kind := range []string{"recovery", "emergency"} {
		active, e := w.timerActive(ctx, r.Plan.ID, kind)
		if e != nil {
			return result, e
		}
		result.RecoveryActive = result.RecoveryActive || active
	}
	if r.Phase == "rolled-back" && present {
		result.State = "rollback-failed"
		return result, errors.New("rolled-back record disagrees with live table")
	}
	if r.Phase == "retained" && (!exact || result.TimerActive || result.RecoveryActive) {
		result.State = "retention-inconclusive"
		return result, errors.New("retained record disagrees with live kernel or recovery units")
	}
	// A prepared record has no table yet and still reserves its port. Any later
	// phase whose table is gone is not a successful rollback.
	if !present && r.Phase != "rolled-back" && r.Phase != "prepared" {
		return result, errors.New("accepted record has no installed table")
	}
	return result, nil
}
func (w *networkWorker) ensurePortAvailable(r networkRootRecord) error {
	entries, err := os.ReadDir(w.directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		otherID := strings.TrimSuffix(name, ".json")
		if otherID == r.Plan.ID || !networkIDPattern.MatchString(otherID) {
			continue
		}
		other, err := w.read(otherID)
		if err != nil {
			return fmt.Errorf("cannot verify port ownership against %s: %w", otherID, err)
		}
		if other.Plan.Port == r.Plan.Port && other.Phase != "rolled-back" {
			return fmt.Errorf("conflicting active guard %s for port %d", otherID, r.Plan.Port)
		}
	}
	return nil
}
func (w *networkWorker) apply(ctx context.Context, r networkRootRecord, executable string) (NetworkWorkerResult, error) {
	result := NetworkWorkerResult{ID: r.Plan.ID, Digest: r.Plan.Digest, RuntimeOnly: true}
	gate := safety.Check(nil, fmt.Sprintf("nft create scoped runtime loopback TCP guard for port %d plan %s", r.Plan.Port, r.Plan.ID), nil)
	if gate.Blocked {
		return result, errors.New(gate.Reason)
	}
	if err := w.ensurePortAvailable(r); err != nil {
		return result, err
	}
	r.Marker = "axis-network-guard:" + r.Plan.ID + ":" + r.Plan.Digest
	r.Phase = "prepared"
	r.Deadline = w.now().Add(time.Duration(r.Plan.RollbackSeconds) * time.Second)
	present, _, _, err := w.kernel(ctx, r)
	if err != nil {
		return result, err
	}
	if present {
		return result, errors.New("pre-existing table refused")
	}
	// Refuse an unusable snapshot filesystem before any plan ID is consumed.
	// A crash while copying still leaves a prepared record the same plan can
	// resume. A returned copy or arm error rolls that record back, because no
	// table exists yet and the port must not stay reserved.
	if err = w.prepareSnapshotRoot(); err != nil {
		return result, err
	}
	if err = w.persistPrepared(&r, executable); err != nil {
		return result, err
	}
	fail := func(cause error) (NetworkWorkerResult, error) {
		recovery, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		out, e := w.rollback(recovery, r, true)
		return out, errors.Join(cause, e)
	}
	if err = w.copySnapshot(&r, executable); err != nil {
		return fail(err)
	}
	if err = w.arm(ctx, r, "rollback", r.Plan.RollbackSeconds); err != nil {
		return fail(err)
	}
	if !r.Deadline.After(w.now().Add(30 * time.Second)) {
		return fail(errors.New("insufficient rollback margin"))
	}
	batch := networkNFTBatch(r)
	if _, err = w.command(ctx, "nft", []string{"--check", "--file", "-"}, batch, false); err != nil {
		return fail(err)
	}
	if !r.Deadline.After(w.now().Add(30 * time.Second)) {
		return fail(errors.New("insufficient rollback margin"))
	}
	active, err := w.timerActive(ctx, r.Plan.ID, "rollback")
	if err != nil || !active {
		return fail(errors.Join(err, errors.New("rollback timer prerequisite lost")))
	}
	if _, err = w.command(ctx, "nft", []string{"--file", "-"}, batch, true); err != nil {
		return fail(err)
	}
	present, owned, exact, err := w.kernel(ctx, r)
	if err != nil || !present || !owned || !exact {
		return fail(errors.Join(err, errors.New("installed table does not match plan")))
	}
	r.Phase = "applied-pending-verification"
	if err = w.write(w.path(r.Plan.ID), r); err != nil {
		return fail(err)
	}
	observed, err := w.observe(ctx, r)
	if err != nil {
		return fail(err)
	}
	if observed.State != "applied-pending-verification" || !networkTablePresent(observed.TablePresent) || !observed.RuleExact || !observed.TimerActive || observed.RecoveryActive {
		return fail(errors.New("final apply observation lost exact rule or independent rollback"))
	}
	return observed, nil
}
func (w *networkWorker) ensureRecovery(ctx context.Context, r networkRootRecord) error {
	for _, kind := range []string{"rollback", "recovery", "emergency"} {
		active, err := w.timerActive(ctx, r.Plan.ID, kind)
		if err == nil && active {
			return nil
		}
	}
	if err := w.arm(ctx, r, "emergency", 60); err != nil {
		return fmt.Errorf("recovery-unavailable: %w", err)
	}
	return nil
}
func (w *networkWorker) rollback(ctx context.Context, r networkRootRecord, disarm bool) (NetworkWorkerResult, error) {
	result := NetworkWorkerResult{ID: r.Plan.ID, Digest: r.Plan.Digest, RuntimeOnly: true, State: "rollback-failed"}
	present, owned, _, err := w.kernel(ctx, r)
	listed := err == nil
	if err == nil && present && !owned {
		err = errors.New("table ownership marker mismatch; replacement not removed")
	}
	if err == nil && present {
		_, err = w.command(ctx, "nft", []string{"delete", "table", "inet", networkTable(r.Plan.ID)}, nil, true)
	}
	if err == nil {
		present, _, _, err = w.kernel(ctx, r)
		listed = err == nil
		if err == nil && present {
			err = errors.New("owned table remains after deletion")
		}
	}
	if err != nil {
		r.Phase = "rollback-failed"
		writeErr := w.write(w.path(r.Plan.ID), r)
		recoveryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		recoveryErr := w.ensureRecovery(recoveryCtx, r)
		timerActive, timerErr := w.timerActive(recoveryCtx, r.Plan.ID, "rollback")
		var recoveryActive bool
		var recCheckErr error
		for _, kind := range []string{"recovery", "emergency"} {
			active, e := w.timerActive(recoveryCtx, r.Plan.ID, kind)
			if e != nil {
				recCheckErr = errors.Join(recCheckErr, e)
				continue
			}
			recoveryActive = recoveryActive || active
		}
		if listed {
			result.TablePresent = networkBool(present)
		}
		result.TimerActive = timerActive
		result.RecoveryActive = recoveryActive
		combined := errors.Join(err, writeErr, recoveryErr, timerErr, recCheckErr)
		result.Error = combined.Error()
		return result, combined
	}
	r.Phase = "rolled-back"
	if err = w.write(w.path(r.Plan.ID), r); err != nil {
		recoveryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		timerActive, timerErr := w.timerActive(recoveryCtx, r.Plan.ID, "rollback")
		var recoveryActive bool
		var recCheckErr error
		for _, kind := range []string{"recovery", "emergency"} {
			active, e := w.timerActive(recoveryCtx, r.Plan.ID, kind)
			if e != nil {
				recCheckErr = errors.Join(recCheckErr, e)
				continue
			}
			recoveryActive = recoveryActive || active
		}
		result.TablePresent = networkBool(present)
		result.TimerActive = timerActive
		result.RecoveryActive = recoveryActive
		combined := errors.Join(err, timerErr, recCheckErr)
		result.Error = combined.Error()
		return result, combined
	}
	if disarm {
		for _, kind := range []string{"rollback", "recovery", "emergency"} {
			if e := w.disarm(ctx, r.Plan.ID, kind); e != nil {
				err = errors.Join(err, e)
			}
		}
	}
	result, e := w.observe(ctx, r)
	return result, errors.Join(err, e)
}
func (w *networkWorker) keep(ctx context.Context, r networkRootRecord) (NetworkWorkerResult, error) {
	if r.Phase != "applied-pending-verification" {
		return NetworkWorkerResult{ID: r.Plan.ID, RuntimeOnly: true}, errors.New("keep requires pending state")
	}
	gate := safety.Check(nil, fmt.Sprintf("retain scoped runtime loopback TCP guard for port %d plan %s", r.Plan.Port, r.Plan.ID), nil)
	if gate.Blocked {
		return NetworkWorkerResult{}, errors.New(gate.Reason)
	}
	if err := w.arm(ctx, r, "recovery", 60); err != nil {
		return NetworkWorkerResult{ID: r.Plan.ID, RuntimeOnly: true}, err
	}
	// Every failure after recovery is armed uses an independent cleanup context;
	// caller cancellation must not disable rollback or its surviving timer.
	fail := func(cause error) (NetworkWorkerResult, error) {
		cleanup, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		out, e := w.rollback(cleanup, r, false)
		return out, errors.Join(cause, e)
	}
	if err := w.disarm(ctx, r.Plan.ID, "rollback"); err != nil {
		return fail(err)
	}
	present, owned, exact, err := w.kernel(ctx, r)
	if err != nil || !present || !owned || !exact {
		return fail(errors.Join(err, errors.New("keep requires exact installed rule")))
	}
	active, err := w.timerActive(ctx, r.Plan.ID, "recovery")
	if err != nil || !active {
		return fail(errors.Join(err, errors.New("recovery timer lost")))
	}
	r.Phase = "retained"
	if err = w.write(w.path(r.Plan.ID), r); err != nil {
		return fail(err)
	}
	if err = w.disarm(ctx, r.Plan.ID, "recovery"); err != nil {
		return fail(err)
	}
	// Re-observe kernel and timer state after final disarm; never report
	// retention if a concurrent nftables reload removed or altered the guard.
	observed, err := w.observe(ctx, r)
	if err != nil {
		return fail(err)
	}
	if observed.State != "retained" || !networkTablePresent(observed.TablePresent) || !observed.RuleExact || observed.TimerActive || observed.RecoveryActive {
		return fail(errors.New("final keep observation lost exact rule or left rollback unit active"))
	}
	return observed, nil
}
