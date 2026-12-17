package discovery

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
)

func TestWatchBeaconChangesReportsListenFailure(t *testing.T) {
	holder, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	port := holder.LocalAddr().(*net.UDPAddr).Port

	// Both listener and broadcaster derive local settings independently.
	// A rejected bind must never initialize a broadcaster.
	settings := 0
	defer stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool {
		settings++
		return false
	})()
	err = WatchBeaconChanges(t.Context(), &config.Config{
		Nodes:     []config.NodeConfig{{Name: "fixture"}},
		Discovery: &config.DiscoveryConfig{Enabled: true, UDPPort: port},
	}, NewBeaconRegistry(), nil)
	if err == nil {
		t.Fatal("expected listen error when the beacon port is already bound")
	}
	if settings != 1 {
		t.Fatalf("failed bind initialized extra worker settings: %d", settings)
	}
}

func TestWatchBeaconChangesDisabledIsNotAnError(t *testing.T) {
	err := WatchBeaconChanges(context.Background(), &config.Config{}, NewBeaconRegistry(), nil)
	if err != nil {
		t.Fatalf("disabled discovery: %v", err)
	}
}

func TestBeaconWatcherDrainsActiveCallback(t *testing.T) {
	ctx, end := context.WithTimeout(t.Context(), 3*time.Second)
	defer end()
	run, stop := context.WithCancel(ctx)
	defer stop()
	entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	port := freeUDPPort(t)
	join, err := StartBeaconWatcher(run, &config.Config{
		Discovery: &config.DiscoveryConfig{Enabled: true, UDPPort: port, BeaconInterval: 60, Secret: "fixture"},
	}, NewBeaconRegistry(), func() {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		close(exited)
	})
	if err != nil {
		t.Fatal(err)
	}
	b := Beacon{Type: "axis", Name: "fixture", IP: "192.0.2.1", StableID: "one", Timestamp: time.Now().UTC()}
	b.Sig = signBeacon(b, "fixture")
	sendBeacon(t, port, b)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("no callback")
	}
	stop()
	done := make(chan bool, 1)
	go func() {
		join()
		select {
		case <-exited:
			done <- true
		default:
			done <- false
		}
	}()
	close(release)
	select {
	case drained := <-done:
		if !drained {
			t.Fatal("watcher relinquished the registry before callback returned")
		}
	case <-ctx.Done():
		t.Fatal("watcher did not drain")
	}
}

func TestListenUDPSharedAllowsConcurrentBind(t *testing.T) {
	first, err := ListenUDPShared(0)
	if err != nil {
		t.Fatalf("first shared bind: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	port := first.LocalAddr().(*net.UDPAddr).Port

	// Simulates the CLI --live scanner binding the beacon port while the
	// daemon's listener already holds it.
	second, err := ListenUDPShared(port)
	if err != nil {
		t.Fatalf("concurrent shared bind on :%d must succeed: %v", port, err)
	}
	t.Cleanup(func() { _ = second.Close() })
}
