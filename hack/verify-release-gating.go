//go:build ignore

// verify-release-gating checks the job wiring in .github/workflows/release.yml
// that lets a release tag push reuse a dry run's Test Gate. actionlint accepts
// a wrongly wired gate (an inverted Test Gate condition, or a publish that
// accepts any skipped Test Gate), so this reads the workflow and asserts the
// needs lists, the conditions, and a truth table of the publish condition.
//
// Run from the module root: go run hack/verify-release-gating.go [workflow]
// Design: docs/superpowers/specs/2026-12-03-release-reuse-dry-run-test-gate-design.md
package main

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

type step struct {
	Name string            `yaml:"name"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

type job struct {
	Name        string            `yaml:"name"`
	If          string            `yaml:"if"`
	Needs       any               `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Steps       []step            `yaml:"steps"`
	Outputs     map[string]string `yaml:"outputs"`
}

type workflow struct {
	Jobs map[string]job `yaml:"jobs"`
}

var problems []string

func failf(format string, args ...any) {
	problems = append(problems, fmt.Sprintf(format, args...))
}

func needsOf(j job) []string {
	switch v := j.Needs.(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return nil
}

// cond strips the optional ${{ }} wrapper and folds whitespace.
func cond(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "${{") && strings.HasSuffix(s, "}}") {
		s = strings.TrimSpace(s[3 : len(s)-2])
	}
	return strings.Join(strings.Fields(s), " ")
}

func hasStep(j job, run string) (step, bool) {
	for _, s := range j.Steps {
		if strings.Contains(s.Run, run) {
			return s, true
		}
	}
	return step{}, false
}

const (
	testIf    = "!cancelled() && (github.event_name != 'push' || needs.dry-run-evidence.outputs.reuse != 'true')"
	reuseRule = "needs.test.result == 'skipped' && needs.dry-run-evidence.outputs.reuse == 'true'"
)

func main() {
	path := ".github/workflows/release.yml"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify-release-gating: %v\n", err)
		os.Exit(1)
	}
	var wf workflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		fmt.Fprintf(os.Stderr, "verify-release-gating: %s: %v\n", path, err)
		os.Exit(1)
	}
	check(wf)
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "verify-release-gating: %s: %s\n", path, p)
		}
		os.Exit(1)
	}
	fmt.Println("release gating checks passed")
}

func check(wf workflow) {
	ev, ok := wf.Jobs["dry-run-evidence"]
	test, okT := wf.Jobs["test"]
	tg, okG := wf.Jobs["tag-gates"]
	rel, okR := wf.Jobs["release"]
	dry, okD := wf.Jobs["dry-run"]
	for name, present := range map[string]bool{"dry-run-evidence": ok, "test": okT, "tag-gates": okG, "release": okR, "dry-run": okD} {
		if !present {
			failf("job %s is missing", name)
		}
	}
	if len(problems) > 0 {
		return
	}

	// (a) Test Gate waits for the lookup and runs unless reuse is true on a push.
	if !slices.Contains(needsOf(test), "dry-run-evidence") {
		failf("test.needs %v lacks dry-run-evidence", needsOf(test))
	}
	if cond(test.If) != testIf {
		failf("test.if = %q, want %q", cond(test.If), testIf)
	}

	// (b) Publish needs exactly these jobs and carries the reuse and tag-gates clauses.
	wantNeeds := []string{"dry-run-evidence", "test", "tag-gates", "validate-version", "security"}
	if got := needsOf(rel); !slices.Equal(got, wantNeeds) {
		failf("release.needs = %v, want %v", got, wantNeeds)
	}
	relIf := cond(rel.If)
	if !strings.Contains(relIf, reuseRule) {
		failf("release.if lacks %q", reuseRule)
	}
	if !strings.Contains(relIf, "needs.tag-gates.result == 'success'") {
		failf("release.if lacks the tag-gates success clause")
	}

	// (c) The dry run still requires a successful Test Gate.
	if !strings.Contains(cond(dry.If), "needs.test.result == 'success'") {
		failf("dry-run.if does not require needs.test.result == 'success'")
	}

	// (d) Tag Checkout Gates re-run the tag-dependent checks on every push.
	if cond(tg.If) != "github.event_name == 'push'" {
		failf("tag-gates.if = %q, want github.event_name == 'push'", cond(tg.If))
	}
	if s, ok := hasStep(tg, "./hack/verify-repo-truth.sh"); !ok {
		failf("tag-gates does not run ./hack/verify-repo-truth.sh")
	} else if !strings.Contains(s.Env["GITHUB_TOKEN"], "secrets.GITHUB_TOKEN") {
		failf("tag-gates runs verify-repo-truth.sh without GITHUB_TOKEN")
	}
	if _, ok := hasStep(tg, "./hack/verify-doc-facts.sh"); !ok {
		failf("tag-gates does not run ./hack/verify-doc-facts.sh")
	}

	// (e) The lookup runs only on push, can read Actions, and owns the kill switch.
	if cond(ev.If) != "github.event_name == 'push'" {
		failf("dry-run-evidence.if = %q, want github.event_name == 'push'", cond(ev.If))
	}
	if ev.Permissions["actions"] != "read" {
		failf("dry-run-evidence lacks permissions actions: read")
	}
	if s, ok := hasStep(ev, "./hack/release-dry-run-reuse.sh"); !ok {
		failf("dry-run-evidence does not run ./hack/release-dry-run-reuse.sh")
	} else if !strings.Contains(s.Env["AXIS_RELEASE_REUSE_DRY_RUN"], "vars.AXIS_RELEASE_REUSE_DRY_RUN") {
		failf("dry-run-evidence does not map vars.AXIS_RELEASE_REUSE_DRY_RUN into the script env")
	}
	if !strings.Contains(ev.Outputs["reuse"], "outputs.reuse") {
		failf("dry-run-evidence does not export the script's reuse output")
	}

	// (f) Truth tables of the publish and dry-run conditions, with GitHub's
	// implicit success() applied when a condition has no status function.
	truthTable(relIf)
	dryRunTable(cond(dry.If))
}

// statusFunc matches a status-check function. A job `if:` without one gets
// GitHub's implicit success(): the job is skipped unless every job it needs,
// directly or through their needs, succeeded.
var statusFunc = regexp.MustCompile(`\b(success|failure|always|cancelled)\s*\(`)

// jobRuns evaluates a job condition the way GitHub does, given the results
// of every job the condition's job depends on, directly or transitively.
func jobRuns(expr string, vars map[string]string, upstream ...string) (bool, error) {
	got, err := eval(expr, vars)
	if err != nil {
		return false, err
	}
	if !statusFunc.MatchString(expr) {
		for _, r := range upstream {
			if r != "success" {
				return false, nil
			}
		}
	}
	return got, nil
}

var (
	results = []string{"success", "skipped", "failure"}
	events  = []struct{ event, dryRun string }{{"push", ""}, {"workflow_dispatch", "false"}, {"workflow_dispatch", "true"}}
)

// lookupResults are the results dry-run-evidence can have for an event: it
// runs only on push, and its script exits 0, but the job can still fail
// (runner loss, timeout).
func lookupResults(event string) []string {
	if event == "push" {
		return []string{"success", "failure"}
	}
	return []string{"skipped"}
}

// truthTable checks release.if: publish exactly when the event publishes,
// validate-version and security succeeded, Test Gate succeeded or was
// skipped on a push because a dry run passed it (reuse == 'true'), and, on a
// push, Tag Checkout Gates succeeded.
func truthTable(expr string) {
	for _, e := range events {
		for _, ev := range lookupResults(e.event) {
			for _, tr := range results {
				for _, ru := range []string{"true", "false", ""} {
					for _, gr := range results {
						for _, vr := range results {
							for _, sr := range results {
								vars := map[string]string{
									"github.event_name":                    e.event,
									"inputs.dry_run":                       e.dryRun,
									"needs.test.result":                    tr,
									"needs.dry-run-evidence.outputs.reuse": ru,
									"needs.tag-gates.result":               gr,
									"needs.validate-version.result":        vr,
									"needs.security.result":                sr,
								}
								got, err := jobRuns(expr, vars, ev, tr, gr, vr, sr)
								if err != nil {
									failf("release.if does not evaluate: %v", err)
									return
								}
								publishEvent := e.event == "push" || e.dryRun == "false"
								testOK := tr == "success" || (e.event == "push" && tr == "skipped" && ru == "true")
								gatesOK := e.event != "push" || gr == "success"
								want := publishEvent && vr == "success" && sr == "success" && testOK && gatesOK
								if got != want {
									failf("release.if = %v, want %v for event=%s dry_run=%q lookup=%s test=%s reuse=%q tag-gates=%s validate-version=%s security=%s",
										got, want, e.event, e.dryRun, ev, tr, ru, gr, vr, sr)
								}
							}
						}
					}
				}
			}
		}
	}
}

// dryRunTable checks dry-run.if: the cross-platform dry run happens exactly
// on a dry_run=true dispatch whose Test Gate, validate-version and security
// all succeeded. Its needs reach dry-run-evidence through test, and that job
// is skipped on dispatch, so the condition needs a status function.
func dryRunTable(expr string) {
	for _, e := range events {
		for _, ev := range lookupResults(e.event) {
			for _, tr := range results {
				for _, vr := range results {
					for _, sr := range results {
						vars := map[string]string{
							"github.event_name":             e.event,
							"inputs.dry_run":                e.dryRun,
							"needs.test.result":             tr,
							"needs.validate-version.result": vr,
							"needs.security.result":         sr,
						}
						got, err := jobRuns(expr, vars, ev, tr, vr, sr)
						if err != nil {
							failf("dry-run.if does not evaluate: %v", err)
							return
						}
						want := e.event == "workflow_dispatch" && e.dryRun == "true" && tr == "success" && vr == "success" && sr == "success"
						if got != want {
							failf("dry-run.if = %v, want %v for event=%s dry_run=%q lookup=%s test=%s validate-version=%s security=%s",
								got, want, e.event, e.dryRun, ev, tr, vr, sr)
						}
					}
				}
			}
		}
	}
}

// eval evaluates the subset of GitHub expression syntax the gating
// conditions use: ||, &&, !, ==, !=, parentheses, 'strings', context paths
// and the status function cancelled() (false here: the run is live).
func eval(expr string, vars map[string]string) (bool, error) {
	p := &parser{toks: tokenize(expr), vars: vars}
	v, err := p.or()
	if err != nil {
		return false, err
	}
	if p.pos != len(p.toks) {
		return false, fmt.Errorf("unexpected %q", p.toks[p.pos])
	}
	return truthy(v), nil
}

func tokenize(s string) []string {
	var toks []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			i++
		case strings.HasPrefix(s[i:], "&&"), strings.HasPrefix(s[i:], "||"),
			strings.HasPrefix(s[i:], "=="), strings.HasPrefix(s[i:], "!="):
			toks = append(toks, s[i:i+2])
			i += 2
		case c == '(' || c == ')' || c == '!':
			toks = append(toks, string(c))
			i++
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return append(toks, s[i:])
			}
			toks = append(toks, s[i:i+j+2])
			i += j + 2
		default:
			j := i
			for j < len(s) && (unicode.IsLetter(rune(s[j])) || unicode.IsDigit(rune(s[j])) || strings.ContainsRune("._-", rune(s[j]))) {
				j++
			}
			if j == i {
				return append(toks, s[i:])
			}
			toks = append(toks, s[i:j])
			i = j
		}
	}
	return toks
}

type parser struct {
	toks []string
	pos  int
	vars map[string]string
}

func (p *parser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

func (p *parser) or() (any, error) {
	l, err := p.and()
	for err == nil && p.peek() == "||" {
		p.pos++
		var r any
		r, err = p.and()
		l = truthy(l) || truthy(r)
	}
	return l, err
}

func (p *parser) and() (any, error) {
	l, err := p.cmp()
	for err == nil && p.peek() == "&&" {
		p.pos++
		var r any
		r, err = p.cmp()
		l = truthy(l) && truthy(r)
	}
	return l, err
}

func (p *parser) cmp() (any, error) {
	l, err := p.unary()
	if err != nil {
		return nil, err
	}
	if op := p.peek(); op == "==" || op == "!=" {
		p.pos++
		r, err := p.unary()
		if err != nil {
			return nil, err
		}
		eq := fmt.Sprint(l) == fmt.Sprint(r)
		return eq == (op == "=="), nil
	}
	return l, nil
}

func (p *parser) unary() (any, error) {
	switch t := p.peek(); {
	case t == "!":
		p.pos++
		v, err := p.unary()
		return !truthy(v), err
	case t == "(":
		p.pos++
		v, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.peek() != ")" {
			return nil, fmt.Errorf("missing )")
		}
		p.pos++
		return v, nil
	case strings.HasPrefix(t, "'"):
		p.pos++
		return strings.Trim(t, "'"), nil
	case t == "cancelled":
		p.pos++
		if p.peek() != "(" || p.pos+1 >= len(p.toks) || p.toks[p.pos+1] != ")" {
			return nil, fmt.Errorf("cancelled must be called")
		}
		p.pos += 2
		return false, nil
	case t != "" && (unicode.IsLetter(rune(t[0]))):
		p.pos++
		v, ok := p.vars[t]
		if !ok {
			return nil, fmt.Errorf("unknown context %q", t)
		}
		return v, nil
	}
	return nil, fmt.Errorf("unexpected %q", p.peek())
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	}
	return v != nil
}
