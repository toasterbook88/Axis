//go:build ignore

// gen-wiki writes the GitHub wiki for toasterbook88/axis from the repo: a CLI
// reference from the cobra tree, exit codes, config fields, HTTP routes and
// MCP tools parsed from source, and a reviewed list of mirrored docs. It
// never pushes; publishing is a separate step.
//
// Run from the module root:
//
//	go run hack/gen-wiki.go -out DIR [-ref REF]
//	go run hack/gen-wiki.go -validate DIR
//
// Design: docs/superpowers/specs/2026-12-23-wiki-generator-design.md
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const repoURL = "https://github.com/toasterbook88/axis"

// Diátaxis groups, in sidebar order.
const (
	tutorial    = "Getting started"
	howTo       = "How-to guides"
	reference   = "Reference"
	explanation = "Explanation"
)

var groups = []string{tutorial, howTo, reference, explanation}

type page struct {
	name  string // wiki page name, file is name + ".md"
	title string
	group string
	src   string // repo path for mirrored docs, "" for generated pages
	hold  string // reason a mirrored doc is left out for now; delete to publish it
}

// mirrored lists the repo docs copied into the wiki. Each describes shipped
// behavior and changed after October 2026; plans, research, audits and the
// worklog stay in the repo. Add a doc here only after checking it against code.
var mirrored = []page{
	{name: "Getting-Started", group: tutorial, src: "docs/operator-quickstart.md", hold: "steps fail on v0.36.0; docs fix pending"},

	{name: "AI-Backends-and-Roles", group: howTo, src: "docs/runbooks/ai-config.md"},
	{name: "Compare-Models", group: howTo, src: "docs/runbooks/model-comparison.md"},
	{name: "Engine-Intent", group: howTo, src: "docs/runbooks/engine-intent.md"},
	{name: "Managed-Target-Service", group: howTo, src: "docs/runbooks/managed-target-service.md"},
	{name: "Daemon-Service", group: howTo, src: "docs/daemon-service.md"},
	{name: "Node-Addresses-and-SSH", group: howTo, src: "docs/runbooks/node-addresses-and-ssh.md"},
	{name: "Resident-Memory-Services", group: howTo, src: "docs/runbooks/resident-memory-services.md"},
	{name: "Network-Guard", group: howTo, src: "docs/runbooks/network-guard.md"},
	{name: "Terminal-Workspace", group: howTo, src: "docs/runbooks/tui.md"},
	{name: "Local-Assist", group: howTo, src: "docs/runbooks/local-assist.md"},
	{name: "Agent-Session-Logs", group: howTo, src: "docs/runbooks/agent-session-logs.md"},
	{name: "A2A-Task-Delegation", group: howTo, src: "docs/runbooks/a2a-task-delegation.md"},
	{name: "External-Agent-Substrate", group: howTo, src: "docs/runbooks/external-agent-substrate.md"},
	{name: "MCP-Network-Tools", group: howTo, src: "docs/runbooks/mcp-network-tools.md"},
	{name: "Troubleshooting", group: howTo, src: "docs/troubleshooting.md", hold: "steps fail on v0.36.0; docs fix pending"},
	{name: "GitHub-Workflows", group: howTo, src: "docs/runbooks/workflows-and-grok-gate.md"},

	{name: "Machine-Output", group: reference, src: "docs/machine-output.md"},
	{name: "Reservations", group: reference, src: "docs/reservations.md"},

	{name: "Architecture", group: explanation, src: "docs/architecture.md"},
	{name: "Doctrine", group: explanation, src: "docs/doctrine.md"},
	{name: "Lifecycle", group: explanation, src: "docs/lifecycle.md"},
	{name: "Current-State", group: explanation, src: "docs/current-state.md"},
}

var generated = []page{
	{name: "CLI-Reference", title: "CLI reference", group: reference},
	{name: "Configuration-Reference", title: "Configuration reference", group: reference},
	{name: "Exit-Codes", title: "Exit codes", group: reference},
	{name: "HTTP-API", title: "HTTP API routes", group: reference},
	{name: "MCP-Tools", title: "MCP tools", group: reference},
}

func main() {
	out := flag.String("out", "", "directory to write the wiki pages into")
	ref := flag.String("ref", "", "git ref for links and banners (default: exact tag at HEAD, else short commit)")
	validate := flag.String("validate", "", "only validate the wiki pages in this directory")
	flag.Parse()

	// Held docs are left out entirely: no page, no link, no sidebar entry.
	kept := mirrored[:0]
	for _, p := range mirrored {
		if p.hold != "" {
			fmt.Fprintf(os.Stderr, "gen-wiki: holding %s: %s\n", p.src, p.hold)
			continue
		}
		kept = append(kept, p)
	}
	mirrored = kept

	if *validate != "" {
		if problems := validateDir(*validate); len(problems) > 0 {
			fail(problems)
		}
		fmt.Printf("gen-wiki: %s is valid\n", *validate)
		return
	}
	if *out == "" {
		fmt.Fprintln(os.Stderr, "gen-wiki: -out or -validate is required")
		os.Exit(2)
	}
	if *ref == "" {
		*ref = defaultRef()
	}
	// Refuse a directory that already holds pages: stale pages, such as one
	// for a doc that is now held, would be validated and published as current.
	if old, _ := filepath.Glob(filepath.Join(*out, "*.md")); len(old) > 0 {
		fail([]string{fmt.Sprintf("-out %s already holds %d .md files; write into an empty directory", *out, len(old))})
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		fail([]string{err.Error()})
	}
	if err := generate(*out, *ref); err != nil {
		fail([]string{err.Error()})
	}
	if problems := validateDir(*out); len(problems) > 0 {
		fail(problems)
	}
	fmt.Printf("gen-wiki: wrote %d pages to %s at %s\n", len(generated)+len(mirrored)+3, *out, *ref)
}

func fail(problems []string) {
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, "gen-wiki: "+p)
	}
	os.Exit(1)
}

func defaultRef() string {
	if b, err := exec.Command("git", "describe", "--exact-match", "--tags", "HEAD").Output(); err == nil {
		return strings.TrimSpace(string(b))
	}
	b, err := exec.Command("git", "rev-parse", "--short=12", "HEAD").Output()
	if err != nil {
		fail([]string{"cannot read HEAD: " + err.Error()})
	}
	return strings.TrimSpace(string(b))
}

func generate(out, ref string) error {
	// GitHub may resolve wiki page names without regard to case, so compare
	// names case-insensitively.
	seen := map[string]bool{"home": true, "_sidebar": true, "_footer": true}
	for _, p := range allPages() {
		k := strings.ToLower(p.name)
		if seen[k] {
			return fmt.Errorf("two pages are named %s (case-insensitive)", p.name)
		}
		seen[k] = true
	}
	banner := func(src string) string {
		if src == "" {
			return fmt.Sprintf("> Generated by [`hack/gen-wiki.go`](%s/blob/%s/hack/gen-wiki.go) from `%s`. Edits made in the wiki are overwritten.\n\n", repoURL, ref, ref)
		}
		return fmt.Sprintf("> Mirrored from [`%s`](%s/blob/%s/%s) at `%s`. [Edit it in the repo](%s/edit/main/%s); edits made in the wiki are overwritten.\n\n", src, repoURL, ref, src, ref, repoURL, src)
	}
	write := func(name, body string) error {
		return os.WriteFile(filepath.Join(out, name+".md"), []byte(body), 0o644)
	}

	// CLI reference, rendered from the cobra tree by a test in cmd/axis.
	abs, err := filepath.Abs(filepath.Join(out, "CLI-Reference.md"))
	if err != nil {
		return err
	}
	cmd := exec.Command("go", "test", "./cmd/axis", "-run", "^TestWikiCLIReference$", "-count=1")
	home, err := os.MkdirTemp("", "axis-wiki-home-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	// Keep the Go caches, as hack/hermetic-go-test.sh does, so the run works
	// offline and does not rebuild cold under the throwaway HOME.
	env := append(os.Environ(), "AXIS_WIKI_CLI_OUT="+abs, "AXIS_HOME=")
	for _, k := range []string{"GOCACHE", "GOMODCACHE", "GOPATH"} {
		v, err := exec.Command("go", "env", k).Output()
		if err != nil {
			return fmt.Errorf("go env %s: %w", k, err)
		}
		env = append(env, k+"="+strings.TrimSpace(string(v)))
	}
	cmd.Env = append(env, "HOME="+home)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("TestWikiCLIReference: %v\n%s", err, b)
	}
	cli, err := os.ReadFile(abs)
	if err != nil {
		return err
	}
	if err := write("CLI-Reference", prependBanner(string(cli), banner(""))); err != nil {
		return err
	}

	exits, err := exitCodesPage()
	if err != nil {
		return err
	}
	cfg, err := configPage(ref)
	if err != nil {
		return err
	}
	routes, err := routesPage(ref)
	if err != nil {
		return err
	}
	tools, err := mcpToolsPage(ref)
	if err != nil {
		return err
	}
	for name, body := range map[string]string{
		"Exit-Codes": exits, "Configuration-Reference": cfg, "HTTP-API": routes, "MCP-Tools": tools,
	} {
		if err := write(name, prependBanner(body, banner(""))); err != nil {
			return err
		}
	}

	pageBySrc := map[string]string{}
	for _, p := range mirrored {
		pageBySrc[p.src] = p.name
	}
	for i, p := range mirrored {
		b, err := os.ReadFile(p.src)
		if err != nil {
			return fmt.Errorf("mirrored doc %s: %w", p.src, err)
		}
		body := rewriteLinks(string(b), p.src, ref, pageBySrc)
		mirrored[i].title = firstHeading(body, p.name)
		if err := write(p.name, prependBanner(body, banner(p.src))); err != nil {
			return err
		}
	}

	if len(brokenLinks) > 0 {
		return fmt.Errorf("broken links in mirrored docs:\n  %s", strings.Join(brokenLinks, "\n  "))
	}
	if err := write("Home", homePage(ref)); err != nil {
		return err
	}
	if err := write("_Sidebar", sidebarPage()); err != nil {
		return err
	}
	return write("_Footer", fmt.Sprintf("Generated from [toasterbook88/axis@%s](%s/tree/%s) by `hack/gen-wiki.go`. Change the repo, not the wiki.\n", ref, repoURL, ref))
}

// prependBanner puts the banner after the page's first heading line, or at the
// top when the page does not open with one.
func prependBanner(body, banner string) string {
	if strings.HasPrefix(body, "# ") {
		if i := strings.Index(body, "\n"); i >= 0 {
			return body[:i+1] + "\n" + banner + strings.TrimLeft(body[i+1:], "\n")
		}
	}
	return banner + body
}

func firstHeading(body, fallback string) string {
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, "# ") {
			return strings.TrimSpace(l[2:])
		}
	}
	return strings.ReplaceAll(fallback, "-", " ")
}

func allPages() []page {
	ps := append([]page{}, generated...)
	return append(ps, mirrored...)
}

func groupUsed(g string) bool {
	for _, p := range allPages() {
		if p.group == g {
			return true
		}
	}
	return false
}

func homePage(ref string) string {
	var b strings.Builder
	b.WriteString("# AXIS\n\n")
	fmt.Fprintf(&b, "AXIS gives a heterogeneous cluster one set of facts and deterministic placement, and `axis agent` works on top of them. This wiki is generated from [the repo](%s) at `%s`; the repo is the source of truth.\n\n", repoURL, ref)
	fmt.Fprintf(&b, "To install and start, read the [README](%s/blob/%s/README.md). Release notes are in the [CHANGELOG](%s/blob/%s/CHANGELOG.md).\n\n", repoURL, ref, repoURL, ref)
	for _, g := range groups {
		if !groupUsed(g) {
			continue
		}
		b.WriteString("## " + g + "\n\n")
		for _, p := range allPages() {
			if p.group == g {
				fmt.Fprintf(&b, "- [%s](%s)\n", p.title, p.name)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func sidebarPage() string {
	var b strings.Builder
	b.WriteString("**[Home](Home)**\n\n")
	for _, g := range groups {
		if !groupUsed(g) {
			continue
		}
		b.WriteString("**" + g + "**\n\n")
		for _, p := range allPages() {
			if p.group == g {
				fmt.Fprintf(&b, "- [%s](%s)\n", p.title, p.name)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// --- link rewriting ---------------------------------------------------------

var (
	inlineLink = regexp.MustCompile(`(!?)\[([^\]]*)\]\(([^)\s]*)((?:\s+"[^"]*")?)\)`)
	refLink    = regexp.MustCompile(`^(\s{0,3}\[[^\]]+\]:\s*)(\S+)(.*)$`)
)

// rewriteLinks maps relative links in a mirrored doc: a link to another
// mirrored doc becomes a wiki page link, any other repo path becomes a GitHub
// URL at ref. Absolute URLs, mail links and in-page anchors are kept. Fenced
// code blocks are left alone.
func rewriteLinks(body, src, ref string, pageBySrc map[string]string) string {
	lines := strings.Split(body, "\n")
	inFence := false
	for i, l := range lines {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := refLink.FindStringSubmatch(l); m != nil {
			lines[i] = m[1] + mapTarget(m[2], src, ref, false, pageBySrc) + m[3]
			continue
		}
		lines[i] = inlineLink.ReplaceAllStringFunc(l, func(s string) string {
			m := inlineLink.FindStringSubmatch(s)
			return m[1] + "[" + m[2] + "](" + mapTarget(m[3], src, ref, m[1] == "!", pageBySrc) + m[4] + ")"
		})
	}
	return strings.Join(lines, "\n")
}

// brokenLinks collects relative links in mirrored docs that do not resolve to
// a repo path; generate fails if any are found.
var brokenLinks []string

func mapTarget(target, src, ref string, image bool, pageBySrc map[string]string) string {
	if target == "" || strings.HasPrefix(target, "#") || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
		return target
	}
	file, anchor, _ := strings.Cut(target, "#")
	if anchor != "" {
		anchor = "#" + anchor
	}
	var p string
	if strings.HasPrefix(file, "/") {
		p = path.Clean(strings.TrimPrefix(file, "/"))
	} else {
		p = path.Clean(path.Join(path.Dir(src), file))
	}
	if strings.HasPrefix(p, "../") || p == ".." {
		brokenLinks = append(brokenLinks, fmt.Sprintf("%s: link %q leaves the repo", src, target))
		return target
	}
	if name, ok := pageBySrc[p]; ok {
		return name + anchor
	}
	kind := "blob"
	st, err := os.Stat(p)
	switch {
	case err != nil:
		brokenLinks = append(brokenLinks, fmt.Sprintf("%s: link %q points at %s, which does not exist", src, target, p))
	case image:
		kind = "raw"
	case st.IsDir():
		kind = "tree"
	}
	return fmt.Sprintf("%s/%s/%s/%s%s", repoURL, kind, ref, p, anchor)
}

// --- validation -------------------------------------------------------------

var anyLink = regexp.MustCompile(`\]\(([^)\s]*)`)

func validateDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{err.Error()}
	}
	pages := map[string]bool{}
	anchors := map[string]map[string]bool{}
	var problems []string
	lower := map[string]string{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".md") {
			n := strings.TrimSuffix(e.Name(), ".md")
			if prev, ok := lower[strings.ToLower(n)]; ok {
				problems = append(problems, fmt.Sprintf("pages %s and %s differ only in case", prev, n))
			}
			lower[strings.ToLower(n)] = n
			pages[n] = true
			if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
				anchors[n] = headingAnchors(string(b))
			}
		}
	}
	for _, need := range []string{"Home", "_Sidebar", "_Footer"} {
		if !pages[need] {
			problems = append(problems, "missing "+need+".md")
		}
	}
	names := make([]string, 0, len(pages))
	for n := range pages {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n+".md"))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		inFence := false
		for i, l := range strings.Split(string(b), "\n") {
			if t := strings.TrimSpace(l); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
				inFence = !inFence
				continue
			}
			if inFence {
				continue
			}
			targets := anyLink.FindAllStringSubmatch(l, -1)
			if m := refLink.FindStringSubmatch(l); m != nil {
				targets = append(targets, []string{m[0], m[2]})
			}
			for _, m := range targets {
				t := m[1]
				where := fmt.Sprintf("%s.md:%d", n, i+1)
				switch {
				case t == "":
					problems = append(problems, where+": empty link target")
				case strings.HasPrefix(t, "#"):
					if !anchors[n][t[1:]] {
						problems = append(problems, fmt.Sprintf("%s: in-page link %q has no matching heading", where, t))
					}
				case strings.Contains(t, "://"), strings.HasPrefix(t, "mailto:"):
				default:
					target, anchor, hasAnchor := strings.Cut(t, "#")
					if !pages[target] {
						problems = append(problems, fmt.Sprintf("%s: link to %q, which is not a wiki page", where, t))
					} else if hasAnchor && !anchors[target][anchor] {
						problems = append(problems, fmt.Sprintf("%s: link to %q, which has no heading #%s", where, t, anchor))
					}
				}
			}
		}
	}
	return problems
}

var closingHashes = regexp.MustCompile(`\s+#+\s*$`)

var nonSlug = regexp.MustCompile(`[^\p{L}\p{N}_\- ]`)

// headingAnchors returns the anchors GitHub gives a page's headings: lower
// case, punctuation dropped, spaces to hyphens, repeats suffixed -1, -2.
func headingAnchors(body string) map[string]bool {
	out := map[string]bool{}
	seen := map[string]int{}
	inFence := false
	for _, l := range strings.Split(body, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(l, "#") {
			continue
		}
		h := strings.TrimSpace(strings.TrimLeft(l, "#"))
		h = strings.TrimSpace(closingHashes.ReplaceAllString(h, ""))
		slug := strings.ReplaceAll(nonSlug.ReplaceAllString(strings.ToLower(h), ""), " ", "-")
		if n := seen[slug]; n > 0 {
			out[fmt.Sprintf("%s-%d", slug, n)] = true
		} else {
			out[slug] = true
		}
		seen[slug]++
	}
	return out
}

// --- source-derived pages ---------------------------------------------------

func parseFile(name string) (*ast.File, *token.FileSet, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
	return f, fset, err
}

func parseDir(dir string) ([]*ast.File, *token.FileSet, []string, error) {
	fset := token.NewFileSet()
	matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, nil, nil, err
	}
	sort.Strings(matches)
	var files []*ast.File
	var names []string
	for _, m := range matches {
		if strings.HasSuffix(m, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, m, nil, parser.ParseComments)
		if err != nil {
			return nil, nil, nil, err
		}
		files = append(files, f)
		names = append(names, m)
	}
	return files, fset, names, nil
}

func exitCodesPage() (string, error) {
	f, _, err := parseFile("cmd/axis/exit.go")
	if err != nil {
		return "", err
	}
	var rows []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, s := range gd.Specs {
			vs := s.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, "Exit") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					continue
				}
				rows = append(rows, fmt.Sprintf("| %s | `%s` | %s |", lit.Value, n.Name, cell(commentText(vs.Comment, vs.Doc))))
			}
		}
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("cmd/axis/exit.go: no Exit constants found")
	}
	return "# Exit codes\n\nFrom `cmd/axis/exit.go`. Any other error exits 1.\n\n| Code | Constant | Meaning |\n|---|---|---|\n" + strings.Join(rows, "\n") + "\n", nil
}

func commentText(groups ...*ast.CommentGroup) string {
	for _, g := range groups {
		if g != nil {
			if t := strings.TrimSpace(g.Text()); t != "" {
				return t
			}
		}
	}
	return ""
}

func cell(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return strings.ReplaceAll(s, "|", `\|`)
}

type structIndex map[string]*ast.StructType

// configFiles are the operator YAML files under the AXIS home, each with the
// package and root type that decode it.
// loader is the function that decodes the file; the unknown-keys note
// follows whether its own body calls KnownFields(true).
var configFiles = []struct{ file, dir, root, loader, example string }{
	{"nodes.yaml", "internal/config", "Config", "decodeStrict", "nodes.example.yaml"},
	{"ai.yaml", "internal/config", "AIConfig", "decodeStrictAI", "ai.example.yaml"},
	{"terminals.yaml", "internal/terminals", "HostPolicy", "ParseHostPolicy", ""},
	{"capabilities.yaml", "internal/capability", "policyFile", "LoadPolicies", ""},
}

func configPage(ref string) (string, error) {
	var b strings.Builder
	b.WriteString("# Configuration reference\n\n")
	b.WriteString("Keys come from the `yaml` tags of the types that decode each file under the AXIS home (`~/.axis`, or `$AXIS_HOME`).\n\n")
	for _, cf := range configFiles {
		files, _, _, err := parseDir(cf.dir)
		if err != nil {
			return "", err
		}
		structs := structIndex{}
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				if ts, ok := n.(*ast.TypeSpec); ok {
					if st, ok := ts.Type.(*ast.StructType); ok {
						structs[ts.Name.Name] = st
					}
				}
				return true
			})
		}
		if structs[cf.root] == nil {
			return "", fmt.Errorf("%s: type %s not found", cf.dir, cf.root)
		}
		strict, found := false, false
		for _, f := range files {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Recv != nil || fd.Name.Name != cf.loader || fd.Body == nil {
					continue
				}
				found = true
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || len(call.Args) != 1 {
						return true
					}
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "KnownFields" {
						if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == "true" {
							strict = true
						}
					}
					return true
				})
			}
		}
		if !found {
			return "", fmt.Errorf("%s: loader %s for %s not found; update configFiles", cf.dir, cf.loader, cf.file)
		}
		fmt.Fprintf(&b, "## `~/.axis/%s`\n\n", cf.file)
		if strict {
			fmt.Fprintf(&b, "Decoded by `%s.%s`. Unknown keys are rejected.\n\n", path.Base(cf.dir), cf.root)
		} else {
			fmt.Fprintf(&b, "Decoded by `%s.%s`. Unknown keys are ignored.\n\n", path.Base(cf.dir), cf.root)
		}
		if cf.example != "" {
			if _, err := os.Stat(cf.example); err != nil {
				return "", fmt.Errorf("config example %s: %w", cf.example, err)
			}
			fmt.Fprintf(&b, "A commented example is [`%s`](%s/blob/%s/%s). Which keys are required is checked when the file loads, not shown here.\n\n", cf.example, repoURL, ref, cf.example)
		}
		writeFields(&b, structs, cf.root, "", map[string]bool{})
		b.WriteString("\n")
	}
	return b.String(), nil
}

func writeFields(b *strings.Builder, structs structIndex, typ, prefix string, seen map[string]bool) {
	if prefix == "" {
		b.WriteString("| Key | Type | Description |\n|---|---|---|\n")
	}
	if seen[typ] {
		return
	}
	seen[typ] = true
	defer delete(seen, typ)
	for _, fld := range structs[typ].Fields.List {
		key, inline, skip := yamlKey(fld)
		if skip {
			continue
		}
		elem, shape := typeShape(fld.Type)
		if inline || len(fld.Names) == 0 {
			if structs[elem] != nil {
				writeFields(b, structs, elem, prefix, seen)
			}
			continue
		}
		if key == "" {
			continue
		}
		full := prefix + key
		fmt.Fprintf(b, "| `%s` | %s | %s |\n", full, cell(shape), cell(commentText(fld.Doc, fld.Comment)))
		if structs[elem] != nil {
			child := full
			switch {
			case strings.HasPrefix(shape, "list"):
				child += "[]"
			case strings.HasPrefix(shape, "map"):
				child += ".<name>"
			}
			writeFields(b, structs, elem, child+".", seen)
		}
	}
}

func yamlKey(f *ast.Field) (key string, inline, skip bool) {
	if f.Tag == nil {
		if len(f.Names) == 0 {
			return "", true, false
		}
		return "", false, true
	}
	tag, err := strconv.Unquote(f.Tag.Value)
	if err != nil {
		return "", false, true
	}
	y, ok := lookupTag(tag, "yaml")
	if !ok {
		return "", len(f.Names) == 0, len(f.Names) != 0
	}
	parts := strings.Split(y, ",")
	if parts[0] == "-" {
		return "", false, true
	}
	for _, p := range parts[1:] {
		if p == "inline" {
			return "", true, false
		}
	}
	return parts[0], false, false
}

func lookupTag(tag, key string) (string, bool) {
	for tag != "" {
		tag = strings.TrimLeft(tag, " ")
		i := strings.Index(tag, ":")
		if i <= 0 || i+1 >= len(tag) || tag[i+1] != '"' {
			return "", false
		}
		name := tag[:i]
		rest := tag[i+1:]
		j := 1
		for j < len(rest) && rest[j] != '"' {
			if rest[j] == '\\' {
				j++
			}
			j++
		}
		if j >= len(rest) {
			return "", false
		}
		val, err := strconv.Unquote(rest[:j+1])
		if err != nil {
			return "", false
		}
		if name == key {
			return val, true
		}
		tag = rest[j+1:]
	}
	return "", false
}

// typeShape names a field type in plain words and returns the struct type
// that holds its children, if it is a local struct.
func typeShape(e ast.Expr) (elem, shape string) {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name, t.Name
	case *ast.StarExpr:
		return typeShape(t.X)
	case *ast.ArrayType:
		el, s := typeShape(t.Elt)
		return el, "list of " + s
	case *ast.MapType:
		el, s := typeShape(t.Value)
		_, k := typeShape(t.Key)
		return el, "map " + k + " to " + s
	case *ast.SelectorExpr:
		return "", exprString(t)
	default:
		return "", exprString(e)
	}
}

func exprString(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return exprString(t.X) + "." + t.Sel.Name
	case *ast.InterfaceType:
		return "any"
	}
	return fmt.Sprintf("%T", e)
}

// Auth classes for HTTP routes, named by the wrapper that guards them.
const (
	authNone     = "none"
	authBearer   = "bearer token (open only on a Unix socket with no token configured)"
	authRequired = "bearer token, always"
)

// conditionalRegistrars name functions in internal/api whose routes exist only
// under a flag. The generator fails if one disappears, so the note cannot go stale.
// openRoutes are the only routes allowed to carry no auth wrapper. Any other
// route that comes out unwrapped fails generation, so a refactor that hides
// the wrapper (a variable, a helper) cannot publish an authenticated route as
// open.
var openRoutes = map[string]bool{
	"/health":                      true,
	"/healthz":                     true,
	"/.well-known/agent-card.json": true,
}

var conditionalRegistrars = map[string]string{
	"registerPprofRoutesSource": "only with `axis serve --pprof`",
}

func wrapperAuth(e ast.Expr) string {
	auth := authNone
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			switch id.Name {
			case "withRequiredAuthSource":
				auth = authRequired
				return false
			case "withAuthSource":
				if auth == authNone {
					auth = authBearer
				}
			}
		}
		return true
	})
	return auth
}

type route struct{ pattern, auth, note, where string }

// collectRoutes returns literal HandleFunc patterns per enclosing function.
// fallbackAuth is used where the handler argument names no wrapper.
func collectRoutes(dir, ref string) (map[string][]route, error) {
	files, fset, _, err := parseDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string][]route{}
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				pattern, _ := strconv.Unquote(lit.Value)
				pos := fset.Position(lit.Pos())
				out[fd.Name.Name] = append(out[fd.Name.Name], route{
					pattern: pattern,
					auth:    wrapperAuth(call.Args[1]),
					where:   fmt.Sprintf("[%s:%d](%s/blob/%s/%s#L%d)", filepath.Base(pos.Filename), pos.Line, repoURL, ref, filepath.ToSlash(pos.Filename), pos.Line),
				})
				return true
			})
		}
	}
	return out, nil
}

func routesPage(ref string) (string, error) {
	apiRoutes, err := collectRoutes("internal/api", ref)
	if err != nil {
		return "", err
	}
	a2aRoutes, err := collectRoutes("internal/a2a", ref)
	if err != nil {
		return "", err
	}
	var routes []route
	for fn, rs := range apiRoutes {
		for _, r := range rs {
			r.note = conditionalRegistrars[fn]
			routes = append(routes, r)
		}
	}
	for fn := range conditionalRegistrars {
		if apiRoutes[fn] == nil {
			return "", fmt.Errorf("internal/api: %s registers no routes; update conditionalRegistrars", fn)
		}
	}

	// a2a routes count only where internal/api mounts them; the wrapper it
	// passes decides their auth.
	files, _, _, err := parseDir("internal/api")
	if err != nil {
		return "", err
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "a2a" {
				return true
			}
			rs := a2aRoutes[sel.Sel.Name]
			auth := authNone
			if len(call.Args) > 2 {
				auth = wrapperAuth(call.Args[len(call.Args)-1])
			}
			for _, r := range rs {
				if r.auth == authNone {
					r.auth = auth
				}
				routes = append(routes, r)
			}
			return true
		})
	}
	if len(routes) == 0 {
		return "", fmt.Errorf("internal/api: no HandleFunc routes found")
	}
	for _, r := range routes {
		if r.auth == authNone && !openRoutes[r.pattern] {
			return "", fmt.Errorf("route %s: cannot classify its auth (no withAuthSource or withRequiredAuthSource in the call); wrap it inline or add it to openRoutes", r.pattern)
		}
		if r.auth != authNone && openRoutes[r.pattern] {
			return "", fmt.Errorf("route %s is listed in openRoutes but is wrapped; remove it from openRoutes", r.pattern)
		}
	}
	sort.SliceStable(routes, func(i, j int) bool { return routes[i].pattern < routes[j].pattern })
	var b strings.Builder
	fmt.Fprintf(&b, "# HTTP API routes\n\n`axis serve` (the local HTTP API) registers %d routes, from `internal/api` and the `internal/a2a` handlers it mounts. Request and response shapes are in the handlers linked below. The MCP server's `/mcp` endpoint belongs to `axis mcp serve`; see [MCP tools](MCP-Tools).\n\n", len(routes))
	b.WriteString("| Route | Auth | Note | Registered at |\n|---|---|---|---|\n")
	for _, r := range routes {
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", r.pattern, r.auth, r.note, r.where)
	}
	return b.String(), nil
}

func mcpToolsPage(ref string) (string, error) {
	files, fset, _, err := parseDir("internal/mcp")
	if err != nil {
		return "", err
	}
	type tool struct {
		name, desc, where string
		readOnly          bool
	}
	var tools []tool
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "NewTool" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			t := tool{}
			t.name, _ = strconv.Unquote(lit.Value)
			for _, a := range call.Args[1:] {
				opt, ok := a.(*ast.CallExpr)
				if !ok {
					continue
				}
				osel, ok := opt.Fun.(*ast.SelectorExpr)
				if !ok || len(opt.Args) == 0 {
					continue
				}
				switch osel.Sel.Name {
				case "WithDescription":
					if s, ok := opt.Args[0].(*ast.BasicLit); ok {
						t.desc, _ = strconv.Unquote(s.Value)
					}
				case "WithReadOnlyHintAnnotation":
					if id, ok := opt.Args[0].(*ast.Ident); ok && id.Name == "true" {
						t.readOnly = true
					}
				}
			}
			pos := fset.Position(lit.Pos())
			t.where = fmt.Sprintf("[%s:%d](%s/blob/%s/%s#L%d)", filepath.Base(pos.Filename), pos.Line, repoURL, ref, filepath.ToSlash(pos.Filename), pos.Line)
			tools = append(tools, t)
			return true
		})
	}
	if len(tools) == 0 {
		return "", fmt.Errorf("internal/mcp: no NewTool registrations found")
	}
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].name < tools[j].name })
	ro := 0
	for _, t := range tools {
		if t.readOnly {
			ro++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# MCP tools\n\n`axis mcp serve` exposes %d tools: %d marked read-only and %d not marked read-only. Start the server with `axis mcp serve` (`--transport stdio`, the default, or `http`, which serves `/mcp`); see [CLI reference](CLI-Reference#axis-mcp-serve).\n\n", len(tools), ro, len(tools)-ro)
	b.WriteString("| Tool | Read-only | Description | Source |\n|---|---|---|---|\n")
	for _, t := range tools {
		r := "no"
		if t.readOnly {
			r = "yes"
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", t.name, r, cell(t.desc), t.where)
	}
	return b.String(), nil
}
