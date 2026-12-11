package netutil

import (
	"net"
	"testing"
)

func TestValidateOutboundURL(t *testing.T) {
	for _, test := range []struct {
		name    string
		rawURL  string
		wantErr bool
	}{
		{name: "https public ip", rawURL: "https://8.8.8.8/api"},
		{name: "unresolvable host fails closed", rawURL: "https://host.invalid/api", wantErr: true},
		{name: "empty", wantErr: true},
		{name: "file", rawURL: "file:///tmp/data", wantErr: true},
		{name: "javascript", rawURL: "javascript:alert(1)", wantErr: true},
		{name: "no host", rawURL: "https:///path", wantErr: true},
		{name: "loopback ip", rawURL: "http://127.0.0.1:8080", wantErr: true},
		{name: "loopback name", rawURL: "http://localhost:8080", wantErr: true},
		{name: "private 10", rawURL: "http://10.0.0.5", wantErr: true},
		{name: "private 192", rawURL: "http://192.168.1.10:9000", wantErr: true},
		{name: "link-local metadata", rawURL: "http://169.254.169.254/latest/meta-data", wantErr: true},
		{name: "unspecified", rawURL: "http://0.0.0.0", wantErr: true},
		{name: "cgnat ip literal", rawURL: "http://100.64.0.1:8080/hook", wantErr: true},
		{name: "cgnat upper bound", rawURL: "http://100.127.255.255", wantErr: true},
		{name: "below cgnat range", rawURL: "http://100.63.0.1", wantErr: false},
		{name: "above cgnat range", rawURL: "http://100.128.0.1", wantErr: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateOutboundURL(test.rawURL); (err != nil) != test.wantErr {
				t.Fatalf("ValidateOutboundURL(%q) error = %v, wantErr=%v", test.rawURL, err, test.wantErr)
			}
		})
	}
}

// TestValidateOutboundURLCGNATHostname verifies a hostname that resolves to a
// CGNAT (100.64.0.0/10) address is rejected, and still passes when explicitly
// allowlisted.
func TestValidateOutboundURLCGNATHostname(t *testing.T) {
	defer ResetInternalAllowlist()

	orig := lookupIP
	lookupIP = func(host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("100.64.0.7")}, nil
	}
	defer func() { lookupIP = orig }()

	if err := ValidateOutboundURL("http://ts-node.internal:41414"); err == nil {
		t.Fatal("expected hostname resolving to a CGNAT address to be rejected")
	}

	AllowInternalHost("ts-node.internal")
	if err := ValidateOutboundURL("http://ts-node.internal:41414"); err != nil {
		t.Fatalf("expected allowlisted CGNAT hostname to pass, got %v", err)
	}
}

// TestValidateOutboundURLCGNATAllowlist verifies the CGNAT range respects the
// same explicit opt-in as loopback and private ranges.
func TestValidateOutboundURLCGNATAllowlist(t *testing.T) {
	defer ResetInternalAllowlist()

	if err := ValidateOutboundURL("http://100.64.0.1:8080"); err == nil {
		t.Fatal("expected CGNAT address to be blocked before allowlisting")
	}

	AllowInternalHost("100.64.0.1")
	if err := ValidateOutboundURL("http://100.64.0.1:8080"); err != nil {
		t.Fatalf("expected allowlisted CGNAT address to pass, got %v", err)
	}
}

func TestValidateOutboundURLAllowlist(t *testing.T) {
	defer ResetInternalAllowlist()

	if err := ValidateOutboundURL("http://127.0.0.1:8080"); err == nil {
		t.Fatal("expected loopback to be blocked before allowlisting")
	}

	AllowInternalHost("127.0.0.1")
	if err := ValidateOutboundURL("http://127.0.0.1:8080"); err != nil {
		t.Fatalf("expected allowlisted loopback to pass, got %v", err)
	}
}
