package facts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

// Run both shipped collector scripts with Darwin-style ifconfig output. A
// private PATH keeps an ip binary on the test runner from hiding the BSD path.
type ifconfigFixtureExec struct {
	fakeRemoteExecutor
	bin string
}

func (e *ifconfigFixtureExec) Run(ctx context.Context, script string) (string, error) {
	cmd := exec.CommandContext(ctx, "bash", "-c", script)
	cmd.Env = []string{"PATH=" + e.bin}
	out, err := cmd.Output()
	return string(out), err
}

func TestRemoteDarwinInterfaceSubnets(t *testing.T) {
	bin := t.TempDir()
	for _, tool := range []string{"awk", "base64", "sed", "tr"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	const fixture = `#!/bin/sh
printf '%s\n' 'en0: flags=8863<UP,BROADCAST,RUNNING> mtu 1500' \
  '    inet 192.0.2.197 netmask 0xffffffc0 broadcast 192.0.2.255' \
  '    inet 192.0.2.3' \
  '    inet 192.0.2.4 netmask 0xff00ff00' \
  '    inet 192.0.2.5 netmask invalid' \
  '    inet 192.0.2.6 netmask 0x0' \
  '    inet 192.0.2.7 netmask 255.255.255.255' \
  '    inet 192.0.2.8 netmask ::ffff:ffff:ff00' \
  '    inet6 2001:db8:abcd::1 prefixlen 64 autoconf' \
  '    inet6 2001:db8::2 prefixlen 129' \
  '    inet6 2001:db8::3' \
  '    inet6 fe80::1%en0 prefixlen 64 scopeid 0x4' \
  'utun0: flags=8051<UP,POINTOPOINT,RUNNING> mtu 1500' \
  '    inet 198.51.100.7 --> 198.51.100.7 netmask 0xffffffff'
`
	for name, script := range map[string]string{"ifconfig": fixture, "uname": "#!/bin/sh\necho Darwin\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c := RemoteCollector{Exec: &ifconfigFixtureExec{bin: bin}}
	facts := &models.NodeFacts{}
	if !c.tryBundleCollect(t.Context(), facts) {
		t.Fatal("could not collect fixture bundle")
	}
	for name, addresses := range map[string][]models.NetworkAddress{
		"bundle": facts.Addresses, "fallback": c.remoteAddresses(t.Context()),
	} {
		t.Run(name, func(t *testing.T) {
			want := []struct{ iface, address, subnet string }{
				{"en0", "192.0.2.197", "192.0.2.192/26"},
				{"en0", "192.0.2.3", ""},
				{"en0", "192.0.2.4", ""},
				{"en0", "192.0.2.5", ""},
				{"en0", "192.0.2.6", "0.0.0.0/0"},
				{"en0", "192.0.2.7", "192.0.2.7/32"},
				{"en0", "192.0.2.8", ""},
				{"en0", "2001:db8:abcd::1", "2001:db8:abcd::/64"},
				{"en0", "2001:db8::2", ""},
				{"en0", "2001:db8::3", ""},
				{"utun0", "198.51.100.7", "198.51.100.7/32"},
			}
			if len(addresses) != len(want) {
				t.Fatalf("addresses = %+v, want %d", addresses, len(want))
			}
			for i, w := range want {
				a := addresses[i]
				if a.Address != w.address || a.Interface != w.iface || a.Subnet != w.subnet {
					t.Errorf("entry %d: got %q %q %q, want %+v", i, a.Interface, a.Address, a.Subnet, w)
				}
			}
		})
	}
}
