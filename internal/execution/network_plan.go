package execution

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const networkPlanLimit = 64 << 10

var networkAliasPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
var networkIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func NetworkPlanDigest(p NetworkPlan) (string, error) {
	p.Digest = ""
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func validateNetworkScope(p NetworkPlan) error {
	if p.Port < 1 || p.Port > 65535 || p.Port == 22 || p.ControlPort < 1 || p.ControlPort > 65535 || p.ControlPort == p.Port {
		return errors.New("invalid target or control port")
	}
	if p.RollbackSeconds < 60 || p.RollbackSeconds > 900 {
		return errors.New("rollback duration must be 60..900 seconds")
	}
	if len(p.Targets) < 1 || len(p.Targets) > 4 || len(p.Peers) < 1 || len(p.Peers) > 4 || len(p.HealthURLs) < 1 || len(p.HealthURLs) > 4 {
		return errors.New("require 1..4 targets, peers and health URLs")
	}
	seen := map[string]bool{}
	for _, s := range p.Targets {
		ip := net.ParseIP(s)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
			return errors.New("targets must be non-loopback unicast IP literals")
		}
		k := ip.String()
		if seen[k] {
			return errors.New("duplicate target")
		}
		seen[k] = true
	}
	seen = map[string]bool{}
	for _, s := range p.Peers {
		if !networkAliasPattern.MatchString(s) {
			return errors.New("invalid SSH peer alias")
		}
		if seen[s] {
			return errors.New("duplicate peer")
		}
		seen[s] = true
	}
	seen = map[string]bool{}
	for _, s := range p.HealthURLs {
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(s, "#") || u.RawQuery != "" || u.ForceQuery || u.Opaque != "" {
			return errors.New("health URLs must be HTTP(S) without credentials, query or fragment")
		}
		if len(s) > 2048 || seen[s] {
			return errors.New("invalid or duplicate health URL")
		}
		seen[s] = true
	}
	return nil
}

func validNetworkIdentity(s string, limit int) bool {
	if len(s) == 0 || len(s) > limit {
		return false
	}
	for _, r := range s {
		if r <= 32 || r >= 127 {
			return false
		}
	}
	return true
}

// ValidateNetworkPlan checks the immutable document. Host authority is checked by callers.
func ValidateNetworkPlan(p NetworkPlan, now time.Time, requireFresh bool) error {
	if p.Schema != 1 || !networkIDPattern.MatchString(p.ID) || !validNetworkIdentity(p.Hostname, 255) || !validNetworkIdentity(p.BootID, 128) || p.UID < 0 {
		return errors.New("invalid plan identity")
	}
	if p.CreatedAt.IsZero() || !p.ExpiresAt.Equal(p.CreatedAt.Add(15*time.Minute)) {
		return errors.New("invalid plan lifetime")
	}
	if requireFresh && (now.Before(p.CreatedAt) || !now.Before(p.ExpiresAt)) {
		return errors.New("plan expired or created in the future")
	}
	if err := validateNetworkScope(p); err != nil {
		return err
	}
	if p.Baseline.ObservedAt.IsZero() || p.Baseline.ObservedAt.Before(p.CreatedAt) || p.Baseline.ObservedAt.After(p.ExpiresAt) {
		return errors.New("invalid baseline timestamp")
	}
	if err := CheckNetworkObservations(p, p.Baseline, false); err != nil {
		return fmt.Errorf("invalid baseline: %w", err)
	}
	digest, err := NetworkPlanDigest(p)
	if err != nil {
		return err
	}
	if len(p.Digest) != 64 || digest != p.Digest {
		return errors.New("plan digest mismatch")
	}
	return nil
}

// Reject repeated object keys rather than accepting the decoder's last value.
func checkNetworkJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	var value func(int) error
	value = func(depth int) error {
		if depth > 64 {
			return errors.New("JSON nesting exceeds limit")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("duplicate or invalid JSON key")
				}
				seen[name] = true
				if err = value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err = value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("invalid JSON delimiter")
		}
		_, err = d.Token()
		return err
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

func decodeNetworkPlan(r io.Reader) (NetworkPlan, error) {
	var p NetworkPlan
	b, err := io.ReadAll(io.LimitReader(r, networkPlanLimit+1))
	if err != nil {
		return p, err
	}
	if len(b) > networkPlanLimit {
		return p, errors.New("plan exceeds 64 KiB")
	}
	if err := checkNetworkJSON(b); err != nil {
		return p, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(&p); err != nil {
		return p, err
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return p, errors.New("trailing plan JSON")
	}
	return p, ValidateNetworkPlan(p, time.Now(), false)
}

func rejectNetworkSymlinks(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	for current := absolute; ; current = filepath.Dir(current) {
		fi, err := os.Lstat(current)
		if err != nil {
			if !os.IsNotExist(err) {
				return err
			}
		} else if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlinked plan path refused")
		}
		if current == filepath.Dir(current) {
			return nil
		}
	}
}

func LoadNetworkPlan(path string) (NetworkPlan, error) {
	var p NetworkPlan
	if err := rejectNetworkSymlinks(path); err != nil {
		return p, err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return p, err
	}
	if !fi.Mode().IsRegular() {
		return p, errors.New("plan must be a regular nonsymlink file")
	}
	f, err := os.Open(path)
	if err != nil {
		return p, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return p, err
	}
	if !os.SameFile(fi, opened) {
		return p, errors.New("plan changed during open")
	}
	return decodeNetworkPlan(f)
}

func SaveNetworkPlan(path string, p NetworkPlan) error {
	if err := rejectNetworkSymlinks(path); err != nil {
		return err
	}
	if err := ValidateNetworkPlan(p, time.Now(), false); err != nil {
		return err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if len(b) > networkPlanLimit {
		return errors.New("plan exceeds 64 KiB")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func NetworkHostIdentity() (string, string, error) {
	h, err := os.Hostname()
	if err != nil {
		return "", "", err
	}
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", "", err
	}
	boot := strings.TrimSpace(string(b))
	if h == "" || boot == "" {
		return "", "", errors.New("host identity unavailable")
	}
	return h, boot, nil
}

type networkBuildDeps struct {
	identity  func() (string, string, error)
	addresses func() ([]net.Addr, error)
	audit     func(context.Context) (NetworkAudit, error)
	probe     func(context.Context, NetworkPlan) (NetworkObservations, error)
	now       func() time.Time
}

func BuildNetworkPlan(ctx context.Context, o NetworkPlanOptions) (NetworkPlan, error) {
	if runtime.GOOS != "linux" {
		return NetworkPlan{}, errors.New("network guard requires Linux")
	}
	return buildNetworkPlan(ctx, o, networkBuildDeps{NetworkHostIdentity, net.InterfaceAddrs, AuditNetwork, ProbeNetworkPlan, time.Now})
}
func buildNetworkPlan(ctx context.Context, o NetworkPlanOptions, d networkBuildDeps) (NetworkPlan, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p := NetworkPlan{Schema: 1, CreatedAt: d.now().UTC(), UID: os.Geteuid(), Port: o.Port, ControlPort: o.ControlPort, RollbackSeconds: o.RollbackSeconds, Targets: append([]string(nil), o.Targets...), Peers: append([]string(nil), o.Peers...), HealthURLs: append([]string(nil), o.HealthURLs...)}
	p.ExpiresAt = p.CreatedAt.Add(15 * time.Minute)
	if p.ControlPort == 0 {
		p.ControlPort = 22
	}
	if p.RollbackSeconds == 0 {
		p.RollbackSeconds = 300
	}
	if err := validateNetworkScope(p); err != nil {
		return p, err
	}
	var err error
	p.Hostname, p.BootID, err = d.identity()
	if err != nil {
		return p, err
	}
	id := make([]byte, 16)
	if _, err = rand.Read(id); err != nil {
		return p, err
	}
	p.ID = hex.EncodeToString(id)
	addrs, err := d.addresses()
	if err != nil {
		return p, err
	}
	assigned := map[string]bool{}
	for _, a := range addrs {
		ip, _, e := net.ParseCIDR(a.String())
		if e == nil {
			assigned[ip.String()] = true
		}
	}
	for _, target := range p.Targets {
		if !assigned[net.ParseIP(target).String()] {
			return p, errors.New("target is not assigned to this host")
		}
	}
	audit, err := d.audit(ctx)
	if err != nil {
		return p, err
	}
	wildcard := false
	for _, l := range audit.Listeners {
		if l.Port == p.Port && l.Wildcard {
			wildcard = true
		}
	}
	if !wildcard {
		return p, errors.New("selected port has no observed wildcard listener")
	}
	p.Baseline, err = d.probe(ctx, p)
	if err != nil {
		return p, err
	}
	if err = CheckNetworkObservations(p, p.Baseline, false); err != nil {
		return p, err
	}
	p.Digest, err = NetworkPlanDigest(p)
	if err != nil {
		return p, err
	}
	return p, ValidateNetworkPlan(p, d.now(), true)
}
