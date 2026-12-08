package llmrouter

import "testing"

func TestDeploymentIdentityPreservesIPv6Scope(t *testing.T) {
	const expanded = "2001:0DB8:0000:0000:0000:0000:0000:0001"
	for _, tc := range []struct{ base, want string }{
		{"http://[" + expanded + "%25LinkA]:9000/service/v1", "http://[2001:db8::1%25LinkA]:9000/service"},
		{"http://[" + expanded + "%25linka]:9000/service/v1", "http://[2001:db8::1%25linka]:9000/service"},
		{"http://[" + expanded + "]:9001/service/v1", "http://[2001:db8::1]:9001/service"},
		{"https://[" + expanded + "]/other%2Fprefix/v1", "https://[2001:db8::1]/other%2Fprefix"},
		{"http://[::ffff:192.0.2.1]/v1", "http://192.0.2.1"},
	} {
		if got := deploymentIdentity(metadataRoot(tc.base)); got != tc.want {
			t.Errorf("identity of %s = %s, want %s", tc.base, got, tc.want)
		}
	}
}
