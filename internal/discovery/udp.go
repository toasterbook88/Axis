package discovery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/buildinfo"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

var interfaceAddrs = net.InterfaceAddrs

// routeSourceIP is the IPv4 the kernel selects as the source of the default
// route. Tests replace it. A nil result means the route is unknown.
var routeSourceIP = kernelRouteSourceIP

// beaconPayload is the canonical signed portion of a beacon — all fields
// except the Sig itself. Must stay in sync with Beacon when fields are added.
type beaconPayload struct {
	Type      string    `json:"t"`
	Name      string    `json:"n"`
	Hostname  string    `json:"h"`
	StableID  string    `json:"id,omitempty"`
	IP        string    `json:"ip"`
	SSHPort   int       `json:"p"`
	Role      string    `json:"r"`
	Version   string    `json:"v"`
	Timestamp time.Time `json:"ts"`
}

type Beacon struct {
	Type      string    `json:"t"`
	Name      string    `json:"n"`
	Hostname  string    `json:"h"`
	StableID  string    `json:"id,omitempty"`
	IP        string    `json:"ip"`
	SSHPort   int       `json:"p"`
	Role      string    `json:"r"`
	Version   string    `json:"v"`
	Timestamp time.Time `json:"ts"`
	// Sig is HMAC-SHA256(secret, canonical-beacon-JSON) hex-encoded.
	// Empty when no secret is configured (open/unsecured beacons).
	Sig string `json:"sig,omitempty"`
}

// signBeacon computes HMAC-SHA256(secret, json(payload)) and returns the hex
// signature. Returns empty string if secret is empty (no-auth mode).
func signBeacon(b Beacon, secret string) string {
	if secret == "" {
		return ""
	}
	payload := beaconPayload{
		Type: b.Type, Name: b.Name, Hostname: b.Hostname, StableID: b.StableID, IP: b.IP,
		SSHPort: b.SSHPort, Role: b.Role, Version: b.Version, Timestamp: b.Timestamp,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

// verifyBeacon validates the beacon's HMAC signature against the shared
// secret. When secret is empty, all beacons without a Sig pass (open mode).
// When secret is set, only beacons with a valid Sig are accepted.
func verifyBeacon(b Beacon, secret string) bool {
	if secret == "" {
		return b.Sig == "" // accept only unsigned beacons in open mode
	}
	expected := signBeacon(b, secret)
	return hmac.Equal([]byte(b.Sig), []byte(expected))
}

func startUDP(ctx context.Context, cfg *config.Config, discovered map[string]config.NodeConfig, mu *sync.Mutex) func() {
	var workers sync.WaitGroup
	pc, secret, err := openBeaconListener(cfg)
	if err != nil {
		return workers.Wait
	}
	startBeaconBroadcaster(ctx, &workers, cfg)
	listenForBeacons(ctx, &workers, pc, secret, func(b Beacon) {
		mu.Lock()
		mergeBeaconNode(discovered, b)
		mu.Unlock()
	})
	return workers.Wait
}

// WatchBeaconChanges runs a long-lived beacon broadcaster/listener pair and
// updates the provided registry as beacon-derived nodes appear, change, or age
// out. onChange is called only when the observed registry meaningfully changes.
//
// A non-nil error means the UDP listener did not start. Callers must not
// treat an empty registry as "no peers" in that case — the scan never ran.
func WatchBeaconChanges(ctx context.Context, cfg *config.Config, registry *BeaconRegistry, onChange func()) error {
	_, err := StartBeaconWatcher(ctx, cfg, registry, onChange)
	return err
}

// StartBeaconWatcher returns a join function for owners that replace watcher
// generations. Cancel ctx, then join before resetting or reusing the registry.
func StartBeaconWatcher(ctx context.Context, cfg *config.Config, registry *BeaconRegistry, onChange func()) (func(), error) {
	var workers sync.WaitGroup
	if cfg == nil || cfg.Discovery == nil || !cfg.Discovery.Enabled || registry == nil {
		return workers.Wait, nil
	}
	if err := ctx.Err(); err != nil {
		return workers.Wait, err
	}
	pc, secret, err := openBeaconListener(cfg)
	if err != nil {
		return workers.Wait, err
	}

	startBeaconBroadcaster(ctx, &workers, cfg)
	listenForBeacons(ctx, &workers, pc, secret, func(b Beacon) {
		if registry.UpdateFromBeacon(b) && onChange != nil {
			onChange()
		}
	})

	workers.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if registry.PruneExpired(now.UTC()) && onChange != nil {
					onChange()
				}
			}
		}
	})
	return workers.Wait, nil
}

func startBeaconBroadcaster(ctx context.Context, workers *sync.WaitGroup, cfg *config.Config) {
	port, interval, _, beacon, ok := udpSettings(cfg)
	if !ok {
		return
	}

	workers.Go(func() {
		conn, err := openBeaconSender()
		if err != nil {
			return
		}
		defer conn.Close()

		ticker := time.NewTicker(time.Duration(interval) * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				refreshBeaconAddress(&beacon)
				beacon.Timestamp = time.Now().UTC()
				beacon.Sig = signBeacon(beacon, udpSecret(cfg))
				data, err := json.Marshal(beacon)
				if err != nil {
					continue
				}
				_ = sendBeaconPacket(conn, data, &net.UDPAddr{IP: net.IPv4bcast, Port: port})
			}
		}
	})
}

// openBeaconSender opens the socket the broadcaster writes beacons through.
// It is unconnected and bound to the wildcard address, so the kernel picks
// the current source address on every send instead of pinning the one that
// existed when the socket opened. Go enables SO_BROADCAST on UDP sockets.
func openBeaconSender() (*net.UDPConn, error) {
	return net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
}

// sendBeaconPacket writes one beacon datagram to the given destination.
func sendBeaconPacket(conn *net.UDPConn, data []byte, to *net.UDPAddr) error {
	_, err := conn.WriteToUDP(data, to)
	return err
}

// ListenUDPShared binds a UDP port with SO_REUSEADDR and SO_REUSEPORT so the
// daemon's long-lived beacon listener and the CLI's temporary --live scanner
// can share the discovery plane. Without it, running `axis mesh peers --live`
// on a node whose daemon already holds the beacon port fails with
// address-already-in-use instead of scanning.
//
// SO_REUSEPORT distributes datagrams across all sharing sockets, so a live
// scan briefly takes a share of beacons from the daemon. The beacon interval
// (default 3s) and the daemon refresh window (default 60s) tolerate that.
func ListenUDPShared(port int) (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: controlReusePort}
	pc, err := lc.ListenPacket(context.Background(), "udp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, err
	}
	udpConn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("discovery: udp listen returned %T", pc)
	}
	return udpConn, nil
}

// controlReusePort sets SO_REUSEADDR and SO_REUSEPORT on the bound socket so
// multiple processes can share one UDP discovery port.
func controlReusePort(network, address string, conn syscall.RawConn) error {
	return conn.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	})
}

func openBeaconListener(cfg *config.Config) (*net.UDPConn, string, error) {
	port, _, secret, _, ok := udpSettings(cfg)
	if !ok {
		return nil, "", net.InvalidAddrError("discovery disabled")
	}
	pc, err := ListenUDPShared(port)
	if err != nil {
		return nil, "", err
	}
	return pc, secret, nil
}

func listenForBeacons(ctx context.Context, workers *sync.WaitGroup, pc *net.UDPConn, secret string, onBeacon func(Beacon)) {
	workers.Go(func() {
		<-ctx.Done()
		_ = pc.Close()
	})
	workers.Go(func() {
		defer pc.Close()

		buf := make([]byte, 1024)
		for {
			n, _, err := pc.ReadFromUDP(buf)
			if err != nil || ctx.Err() != nil {
				return
			}

			var b Beacon
			if err := json.Unmarshal(buf[:n], &b); err == nil && b.Type == "axis" {
				if !verifyBeacon(b, secret) {
					continue
				}
				if time.Since(b.Timestamp) > beaconTTL {
					continue
				}
				onBeacon(b)
			}
		}
	})
}

func udpSettings(cfg *config.Config) (int, int, string, Beacon, bool) {
	if cfg == nil || cfg.Discovery == nil || !cfg.Discovery.Enabled {
		return 0, 0, "", Beacon{}, false
	}

	port := 42424
	interval := 3
	if cfg.Discovery.UDPPort > 0 {
		port = cfg.Discovery.UDPPort
	}
	if cfg.Discovery.BeaconInterval > 0 {
		interval = cfg.Discovery.BeaconInterval
	}

	hostname, _ := os.Hostname()
	localStableID := models.CurrentLocalStableID()
	localName := hostname
	localRole := "unknown"
	localSSHPort := 22
	for _, n := range cfg.Nodes {
		if discoveryIsLocalConfig(n) {
			localName = n.Name
			localRole = n.Role
			localSSHPort = n.EffectiveSSHPort()
			break
		}
	}

	beacon := Beacon{
		Type:     "axis",
		Name:     localName,
		Hostname: hostname,
		StableID: localStableID,
		IP:       localIP(),
		SSHPort:  localSSHPort,
		Role:     localRole,
		Version:  buildinfo.Version,
	}
	return port, interval, cfg.Discovery.Secret, beacon, true
}

func udpSecret(cfg *config.Config) string {
	if cfg == nil || cfg.Discovery == nil {
		return ""
	}
	return cfg.Discovery.Secret
}

func mergeBeaconNode(discovered map[string]config.NodeConfig, b Beacon) {
	mergeDiscoveredNode(discovered, beaconNodeConfig(b))
}

func mergeDiscoveredNode(discovered map[string]config.NodeConfig, incoming config.NodeConfig) {
	if key, exists := discoveredNodeKey(discovered, incoming.Name, incoming.StableID); exists {
		existing := discovered[key]
		// Keep conflicting alias evidence for reservation checks. A hint
		// must never fill a missing identity pin used to choose a collector.
		existing.ReservationNameClaims = mergeReservationClaims(existing, incoming)
		discovered[key] = existing
		return
	}
	discovered[incoming.Name] = incoming
}

func mergeReservationClaims(nodes ...config.NodeConfig) map[string]string {
	claims := make(map[string]string)
	for _, node := range nodes {
		for name, id := range node.ReservationNameClaims {
			models.MergeReservationNameClaim(claims, name, id)
		}
		if node.StableID != "" {
			models.MergeReservationNameClaim(claims, node.Name, node.StableID)
		}
	}
	return claims
}

func discoveredNodeKey(discovered map[string]config.NodeConfig, name, stableID string) (string, bool) {
	if _, exists := discovered[name]; exists {
		return name, true
	}

	normalizedStableID := models.NormalizeStableID(stableID)
	if normalizedStableID == "" {
		return "", false
	}

	for key, node := range discovered {
		if models.NormalizeStableID(node.StableID) == normalizedStableID {
			return key, true
		}
	}
	return "", false
}

// localIP is the address written into a discovery beacon. It prefers the
// kernel's default-route source, then the first usable interface address.
// Loopback and link-local addresses are never advertised. A point-to-point
// prefix (/30 or tighter, including a /32 host route) is skipped when any
// wider unicast address exists, so a link that is not the way off the host
// does not win. The result is 127.0.0.1 only when nothing usable is known.
func localIP() string {
	candidates := beaconCandidates(listedInterfaceAddrs())
	if chosen := beaconIPFromRoute(routeSourceIP(), candidates); chosen != "" {
		return chosen
	}
	if chosen := firstBeaconCandidate(candidates); chosen != "" {
		return chosen
	}
	return "127.0.0.1"
}

// refreshBeaconAddress keeps a long-lived beacon on the current address.
// localIP reports 127.0.0.1 when the lookup fails, and that value is ignored
// so one missed read does not replace an address peers can already dial.
func refreshBeaconAddress(beacon *Beacon) {
	if beacon == nil {
		return
	}
	ip := localIP()
	if ip == "" || ip == "127.0.0.1" || ip == beacon.IP {
		return
	}
	beacon.IP = ip
}

func listedInterfaceAddrs() []net.Addr {
	addrs, err := interfaceAddrs()
	if err != nil {
		return nil
	}
	return addrs
}

// beaconNarrowPrefix is the first prefix length treated as point-to-point.
// /30 and /31 links, and /32 host routes, lose to any wider unicast address.
const beaconNarrowPrefix = 30

type beaconCandidate struct {
	ip     net.IP
	prefix int
}

func beaconCandidates(addrs []net.Addr) []beaconCandidate {
	candidates := make([]beaconCandidate, 0, len(addrs))
	for _, address := range addrs {
		ipn, ok := address.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipn.IP.To4()
		if !beaconIPv4Usable(ip) {
			continue
		}
		copied := append(net.IP(nil), ip...)
		candidates = append(candidates, beaconCandidate{ip: copied, prefix: ipv4Prefix(ipn.Mask)})
	}
	return candidates
}

func beaconIPv4Usable(ip net.IP) bool {
	if ip == nil || ip.To4() == nil {
		return false
	}
	return !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsMulticast() && !ip.IsUnspecified()
}

func ipv4Prefix(mask net.IPMask) int {
	ones, bits := mask.Size()
	if bits != 32 {
		return -1
	}
	return ones
}

func narrowBeaconPrefix(prefix int) bool {
	return prefix >= beaconNarrowPrefix && prefix <= 32
}

func beaconIPFromRoute(route net.IP, candidates []beaconCandidate) string {
	ip := route.To4()
	if !beaconIPv4Usable(ip) {
		return ""
	}
	prefix := -1
	for _, candidate := range candidates {
		if candidate.ip.Equal(ip) {
			prefix = candidate.prefix
			break
		}
	}
	if narrowBeaconPrefix(prefix) && hasWideBeacon(candidates) {
		return ""
	}
	return ip.String()
}

func hasWideBeacon(candidates []beaconCandidate) bool {
	for _, candidate := range candidates {
		if candidate.prefix > 0 && candidate.prefix < beaconNarrowPrefix {
			return true
		}
	}
	return false
}

func firstBeaconCandidate(candidates []beaconCandidate) string {
	for _, candidate := range candidates {
		if !narrowBeaconPrefix(candidate.prefix) {
			return candidate.ip.String()
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0].ip.String()
}

// kernelRouteSourceIP asks the kernel which local IPv4 it would use to reach
// an off-link documentation address. A UDP connect does not transmit a packet.
func kernelRouteSourceIP() net.IP {
	conn, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return nil
	}
	defer conn.Close()
	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || udpAddr == nil {
		return nil
	}
	return udpAddr.IP.To4()
}
