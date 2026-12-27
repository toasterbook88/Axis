package buildinfo

import (
	"runtime/debug"
	"strings"
)

// Source is toolchain evidence. A display commit supplied via ldflags
// cannot establish that the source tree was clean.
type Source struct {
	Revision string
	Clean    bool
	Dirty    bool
	GOOS     string
	GOARCH   string
}

// ReadSource requires explicit, unambiguous Git settings for a clean build.
// Absent VCS metadata is common on builds made outside a checkout.
func ReadSource(info *debug.BuildInfo) Source {
	if info == nil {
		return Source{}
	}
	values := make(map[string]string)
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs", "vcs.revision", "vcs.modified", "GOOS", "GOARCH":
			if _, duplicate := values[setting.Key]; duplicate {
				return Source{}
			}
			values[setting.Key] = setting.Value
		}
	}
	s := Source{GOOS: values["GOOS"], GOARCH: values["GOARCH"], Dirty: values["vcs.modified"] == "true"}
	rev := values["vcs.revision"]
	if values["vcs"] == "git" && len(rev) == 40 && isHexHash(rev) {
		s.Revision = rev
		s.Clean = values["vcs.modified"] == "false"
	}
	return s
}

// MatchesDisplay permits a release abbreviation for reporting only.
// Unlike SameCommit, it rejects a dirty marker or missing clean evidence.
func (s Source) MatchesDisplay(commit string) bool {
	return s.Clean && len(commit) >= 7 && strings.HasPrefix(s.Revision, strings.ToLower(commit))
}
