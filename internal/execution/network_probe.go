package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type networkBoundedOutput struct {
	b        bytes.Buffer
	overflow bool
}

func (w *networkBoundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remain := networkPlanLimit - w.b.Len()
	if len(p) > remain {
		p = p[:remain]
		w.overflow = true
	}
	_, _ = w.b.Write(p)
	return n, nil
}
func runNetworkCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	var out, stderr networkBoundedOutput
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := cmd.Run()
	if out.overflow || stderr.overflow {
		return nil, errors.New("probe output exceeded limit")
	}
	if err != nil {
		return nil, fmt.Errorf("%s probe failed: %w", name, err)
	}
	return out.b.Bytes(), nil
}

func AuditNetwork(ctx context.Context) (NetworkAudit, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	a := NetworkAudit{ObservedAt: time.Now().UTC(), Platform: runtime.GOOS, Listeners: []NetworkListener{}, Unknowns: []string{"binding does not establish remote reachability or authentication"}}
	if runtime.GOOS != "linux" {
		a.Unknowns = append(a.Unknowns, "listener collection requires Linux ss")
		return a, errors.New("network audit requires Linux")
	}
	b, err := runNetworkCommand(ctx, "ss", "-H", "-ltn")
	if err != nil {
		a.Unknowns = append(a.Unknowns, "listener collection failed")
		return a, err
	}
	a.Listeners, err = parseNetworkListeners(b)
	if err != nil {
		a.Unknowns = append(a.Unknowns, "listener output could not be parsed")
	}
	return a, err
}
func parseNetworkListeners(b []byte) ([]NetworkListener, error) {
	listeners := []NetworkListener{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 5 || f[0] != "LISTEN" {
			return nil, errors.New("malformed ss listener output")
		}
		endpoint := f[3]
		i := strings.LastIndex(endpoint, ":")
		if i < 1 {
			return nil, errors.New("malformed listener endpoint")
		}
		host := endpoint[:i]
		// ss may put the interface scope outside IPv6 brackets, unlike URL
		// syntax: [2001:db8::10]%mesh0:9099. Preserve the scope in the report.
		if strings.HasPrefix(host, "[") {
			close := strings.IndexByte(host, ']')
			if close < 0 {
				return nil, errors.New("malformed listener brackets")
			}
			address, suffix := host[1:close], host[close+1:]
			if suffix != "" && (!strings.HasPrefix(suffix, "%") || strings.Contains(address, "%")) {
				return nil, errors.New("malformed listener scope")
			}
			host = address + suffix
		}
		if strings.ContainsAny(host, "[]") {
			return nil, errors.New("malformed listener brackets")
		}
		port, err := strconv.Atoi(endpoint[i+1:])
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("invalid listener port")
		}
		address, scope, scoped := strings.Cut(host, "%")
		if scoped && (scope == "" || strings.ContainsAny(scope, "%: \t")) {
			return nil, errors.New("malformed listener scope")
		}
		ip := net.ParseIP(address)
		if address != "*" && ip == nil {
			return nil, errors.New("invalid listener address")
		}
		listeners = append(listeners, NetworkListener{Address: host, Port: port, Wildcard: address == "*" || (ip != nil && ip.IsUnspecified())})
	}
	return listeners, nil
}

// The remote program and its protocol are fixed; only validated IPs and ports vary.
const networkPeerProgram = `import sys,socket,json,errno
port=int(sys.argv[1]); control=int(sys.argv[2]); rows=[]
def check(target,p):
 try:
  with socket.create_connection((target,p),timeout=2): pass
  return True,""
 except socket.timeout: return False,"timeout"
 except OSError as e:
  if e.errno==errno.ECONNREFUSED: return False,"refused"
  if e.errno==errno.ETIMEDOUT: return False,"timeout"
  return False,"inconclusive"
for target in sys.argv[3:]:
 c,ce=check(target,control); p,pe=check(target,port)
 rows.append({"target":target,"port_reachable":p,"control_reachable":c,"port_error":pe,"error":"" if c else "control failed"})
print(json.dumps({"hostname":socket.gethostname(),"rows":rows}))
`

func networkQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func networkPeerArgs(p NetworkPlan, alias string) []string {
	command := "python3 -c " + networkQuote(networkPeerProgram) + " " + strconv.Itoa(p.Port) + " " + strconv.Itoa(p.ControlPort)
	for _, target := range p.Targets {
		command += " " + networkQuote(target)
	}
	return []string{"-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oConnectTimeout=3", "-oConnectionAttempts=1", "-oClearAllForwardings=yes", "-oPermitLocalCommand=no", "-oRequestTTY=no", "--", alias, command}
}
func networkSameHost(a, b string) bool {
	a = strings.ToLower(strings.TrimSuffix(a, "."))
	b = strings.ToLower(strings.TrimSuffix(b, "."))
	if a == b {
		return true
	}
	short, long := a, b
	if strings.Count(a, ".") < strings.Count(b, ".") {
		short, long = a, b
	} else if strings.Count(b, ".") < strings.Count(a, ".") {
		short, long = b, a
	} else {
		return false
	}
	return !strings.Contains(short, ".") && strings.HasPrefix(long, short+".")
}
func parseNetworkPeer(p NetworkPlan, alias string, b []byte) ([]NetworkPeerObservation, error) {
	var response struct {
		Hostname string `json:"hostname"`
		Rows     []struct {
			Target           string  `json:"target"`
			PortReachable    *bool   `json:"port_reachable"`
			ControlReachable *bool   `json:"control_reachable"`
			PortError        *string `json:"port_error"`
			Error            *string `json:"error"`
		} `json:"rows"`
	}
	if len(b) > networkPlanLimit {
		return nil, errors.New("peer output exceeds limit")
	}
	if err := checkNetworkJSON(b); err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&response); err != nil {
		return nil, errors.New("malformed peer probe output")
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing peer output")
	}
	if !validNetworkIdentity(response.Hostname, 255) || networkSameHost(response.Hostname, p.Hostname) {
		return nil, errors.New("independent peer identity not established")
	}
	if len(response.Rows) != len(p.Targets) {
		return nil, errors.New("missing peer target coverage")
	}
	seen := map[string]bool{}
	rows := make([]NetworkPeerObservation, 0, len(response.Rows))
	for _, r := range response.Rows {
		valid := false
		for _, target := range p.Targets {
			if target == r.Target {
				valid = true
			}
		}
		if !valid || seen[r.Target] || r.PortReachable == nil || r.ControlReachable == nil || r.PortError == nil || r.Error == nil {
			return nil, errors.New("invalid peer coverage or malformed result")
		}
		seen[r.Target] = true
		if (*r.PortReachable && *r.PortError != "") || (!*r.PortReachable && *r.PortError != "timeout" && *r.PortError != "refused" && *r.PortError != "inconclusive") {
			return nil, errors.New("inconsistent peer result")
		}
		rows = append(rows, NetworkPeerObservation{Alias: alias, Hostname: response.Hostname, Target: r.Target, PortReachable: *r.PortReachable, ControlReachable: *r.ControlReachable, PortError: *r.PortError, Error: *r.Error})
	}
	return rows, nil
}

type networkProbeDeps struct {
	command func(context.Context, string, ...string) ([]byte, error)
	dial    func(context.Context, string, string) (net.Conn, error)
	health  func(context.Context, string) (int, error)
	now     func() time.Time
}

func networkHTTPHealth(ctx context.Context, u string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext, TLSHandshakeTimeout: 2 * time.Second, ResponseHeaderTimeout: 2 * time.Second, DisableKeepAlives: true, MaxResponseHeaderBytes: 16384}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}
func ProbeNetworkPlan(ctx context.Context, p NetworkPlan) (NetworkObservations, error) {
	return probeNetworkPlan(ctx, p, networkProbeDeps{runNetworkCommand, (&net.Dialer{Timeout: 2 * time.Second}).DialContext, networkHTTPHealth, time.Now})
}
func probeNetworkPlan(ctx context.Context, p NetworkPlan, d networkProbeDeps) (NetworkObservations, error) {
	obs := NetworkObservations{ObservedAt: d.now().UTC(), Peers: []NetworkPeerObservation{}, Health: make([]NetworkHealthObservation, len(p.HealthURLs))}
	if err := validateNetworkScope(p); err != nil {
		return obs, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	peerRows := make([][]NetworkPeerObservation, len(p.Peers))
	var wg sync.WaitGroup
	for i, alias := range p.Peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := d.command(ctx, "ssh", networkPeerArgs(p, alias)...)
			var rows []NetworkPeerObservation
			if err == nil {
				rows, err = parseNetworkPeer(p, alias, b)
			}
			if err != nil {
				for _, target := range p.Targets {
					rows = append(rows, NetworkPeerObservation{Alias: alias, Target: target, Error: "peer probe inconclusive"})
				}
			}
			peerRows[i] = rows
		}()
	}
	for i, u := range p.HealthURLs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, err := d.health(ctx, u)
			r := NetworkHealthObservation{URL: u, Status: status}
			if err != nil {
				r.Error = "health request failed"
			}
			obs.Health[i] = r
		}()
	}
	obs.Local = true
	families := map[string]bool{}
	for _, target := range p.Targets {
		loopback := "::1"
		if net.ParseIP(target).To4() != nil {
			loopback = "127.0.0.1"
		}
		families[loopback] = true
	}
	for _, loopback := range []string{"127.0.0.1", "::1"} {
		if !families[loopback] {
			continue
		}
		cctx, stop := context.WithTimeout(ctx, 2*time.Second)
		conn, err := d.dial(cctx, "tcp", net.JoinHostPort(loopback, strconv.Itoa(p.Port)))
		stop()
		if err != nil {
			obs.Local = false
			obs.LocalError = "loopback connection failed"
		} else {
			_ = conn.Close()
		}
	}
	wg.Wait()
	for _, rows := range peerRows {
		obs.Peers = append(obs.Peers, rows...)
	}
	if ctx.Err() != nil {
		return obs, ctx.Err()
	}
	return obs, nil
}

func CheckNetworkObservations(p NetworkPlan, obs NetworkObservations, blocked bool) error {
	if err := validateNetworkScope(p); err != nil {
		return err
	}
	if !obs.Local || obs.LocalError != "" || obs.ObservedAt.IsZero() {
		return errors.New("local probe failed or inconclusive")
	}
	if len(obs.Peers) != len(p.Peers)*len(p.Targets) || len(obs.Health) != len(p.HealthURLs) {
		return errors.New("missing or excess probe coverage")
	}
	expected := map[string]bool{}
	for _, peer := range p.Peers {
		for _, target := range p.Targets {
			expected[peer+"\x00"+target] = true
		}
	}
	for _, r := range obs.Peers {
		k := r.Alias + "\x00" + r.Target
		if !expected[k] {
			return errors.New("duplicate or unexpected peer observation")
		}
		delete(expected, k)
		if r.Error != "" || r.Hostname == "" || networkSameHost(r.Hostname, p.Hostname) || !r.ControlReachable {
			return errors.New("peer/control probe inconclusive")
		}
		if blocked {
			if r.PortReachable || (r.PortError != "timeout" && r.PortError != "refused") {
				return errors.New("target is reachable or block is inconclusive")
			}
		} else if !r.PortReachable || r.PortError != "" {
			return errors.New("target baseline failed or inconclusive")
		}
	}
	urls := map[string]bool{}
	for _, u := range p.HealthURLs {
		urls[u] = true
	}
	for _, r := range obs.Health {
		if !urls[r.URL] {
			return errors.New("duplicate or unexpected health observation")
		}
		delete(urls, r.URL)
		if r.Error != "" || r.Status < 200 || r.Status >= 300 {
			return errors.New("health check failed or inconclusive")
		}
	}
	return nil
}
