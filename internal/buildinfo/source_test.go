package buildinfo

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestSourceRequiresCleanEvidence(t *testing.T) {
	rev := strings.Repeat("a", 40)
	base := []debug.BuildSetting{
		{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: rev},
		{Key: "GOOS", Value: "linux"}, {Key: "GOARCH", Value: "arm64"},
	}
	for _, tc := range []struct {
		modified     []string
		clean, dirty bool
	}{
		{nil, false, false}, {[]string{"false"}, true, false}, {[]string{"true"}, false, true},
		{[]string{"unknown"}, false, false}, {[]string{"false", "false"}, false, false},
	} {
		info := &debug.BuildInfo{Settings: append([]debug.BuildSetting(nil), base...)}
		for _, v := range tc.modified {
			info.Settings = append(info.Settings, debug.BuildSetting{Key: "vcs.modified", Value: v})
		}
		s := ReadSource(info)
		if s.Clean != tc.clean || s.Dirty != tc.dirty || s.MatchesDisplay(rev[:7]) != tc.clean || s.MatchesDisplay(rev) != tc.clean ||
			s.MatchesDisplay(rev[:6]) || s.MatchesDisplay(rev+"-dirty") || s.MatchesDisplay("unknown") || s.MatchesDisplay("bbbbbbb") {
			t.Errorf("modified %q: %+v", tc.modified, s)
		}
		if tc.clean && (s.GOOS != "linux" || s.GOARCH != "arm64") {
			t.Fatalf("missing platform: %+v", s)
		}
	}
	if ReadSource(nil).Clean || ReadSource(&debug.BuildInfo{}).MatchesDisplay(rev[:7]) {
		t.Fatal("unstamped build marked clean")
	}
}
