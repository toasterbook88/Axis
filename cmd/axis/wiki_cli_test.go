package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/toasterbook88/axis/internal/persist"
)

// TestWikiCLIReference renders the wiki's CLI reference from the live cobra
// tree. hack/gen-wiki.go runs it with AXIS_WIKI_CLI_OUT set to write the page;
// without the variable it only renders and checks the page, so CI catches a
// tree the renderer cannot handle.
// Design: docs/superpowers/specs/2026-12-23-wiki-generator-design.md
func TestWikiCLIReference(t *testing.T) {
	root := newRootCmd()
	page := renderWikiCLI(root)

	visiblePart, hiddenPart, ok := strings.Cut(page, wikiHiddenHeading)
	if !ok {
		t.Fatalf("page has no %q section", wikiHiddenHeading)
	}
	sections := wikiSections(page)
	checked := 0
	var walk func(c *cobra.Command, underHidden bool)
	walk = func(c *cobra.Command, underHidden bool) {
		for _, s := range c.Commands() {
			if s.Name() == "help" {
				continue
			}
			hidden := underHidden || s.Hidden || s.Deprecated != ""
			heading := "\n### `" + s.CommandPath() + "`\n"
			// Every command appears once, in the section its visibility puts it in.
			if hidden {
				if strings.Contains(visiblePart, heading) {
					t.Errorf("hidden command %q rendered in the visible section", s.CommandPath())
				}
				if !strings.Contains(hiddenPart, heading) {
					t.Errorf("hidden command %q missing from the hidden section", s.CommandPath())
				}
			} else if !strings.Contains(visiblePart, heading) {
				t.Errorf("visible command %q missing from the visible section", s.CommandPath())
			}
			// Every non-hidden local flag is listed under the command's own heading.
			body := sections[s.CommandPath()]
			s.LocalFlags().VisitAll(func(f *pflag.Flag) {
				if !f.Hidden && !strings.Contains(body, "`--"+f.Name+"`") && !strings.Contains(body, ", --"+f.Name+"`") {
					t.Errorf("%s: flag --%s missing under its heading", s.CommandPath(), f.Name)
				}
			})
			checked++
			walk(s, hidden)
		}
	}
	walk(root, false)
	if checked == 0 {
		t.Fatal("root has no commands")
	}
	global, _, _ := strings.Cut(page, "\n## Commands\n")
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if !strings.Contains(global, "`--"+f.Name+"`") {
			t.Errorf("global flag --%s missing from the global flags section", f.Name)
		}
		if n := strings.Count(page, "`--"+f.Name+"`"); n != 1 {
			t.Errorf("global flag --%s listed %d times, want once", f.Name, n)
		}
	})
	if runtime.GOOS == "linux" && !strings.Contains(page, "`cmd/axis/model_apply_linux.go`") {
		t.Error("page rendered on linux does not name model_apply_linux.go as platform-specific")
	}

	if out := os.Getenv("AXIS_WIKI_CLI_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(page), 0o644); err != nil {
			t.Fatalf("write %s: %v", out, err)
		}
	}
}

// wikiSections maps each "### `path`" heading to the text up to the next
// heading.
func wikiSections(page string) map[string]string {
	out := map[string]string{}
	parts := strings.Split(page, "\n### `")
	for _, p := range parts[1:] {
		path, rest, ok := strings.Cut(p, "`\n")
		if !ok {
			continue
		}
		if i := strings.Index(rest, "\n## "); i >= 0 {
			rest = rest[:i]
		}
		out[path] = rest
	}
	return out
}

// TestWikiCLIReferenceDeterministic renders the page under two AXIS homes and
// requires identical output that names neither, so the published page never
// carries the runner's home directory or a temp path.
func TestWikiCLIReferenceDeterministic(t *testing.T) {
	render := func() (string, string) {
		dir := filepath.Join(t.TempDir(), ".axis")
		t.Setenv(persist.AxisHomeEnv, dir)
		return renderWikiCLI(newRootCmd()), dir
	}
	a, dirA := render()
	b, dirB := render()
	if a != b {
		t.Fatal("CLI page differs between two AXIS_HOME values")
	}
	// With AXIS_HOME unset the AXIS home follows HOME; the page must not change.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(persist.AxisHomeEnv, "")
	if c := renderWikiCLI(newRootCmd()); c != a {
		t.Fatal("CLI page differs when the AXIS home comes from HOME")
	}
	for _, d := range []string{dirA, dirB, filepath.Dir(dirA), home} {
		if strings.Contains(a, d) {
			t.Fatalf("CLI page contains the temp path %q", d)
		}
	}
	if !strings.Contains(a, "~/.axis/") {
		t.Fatal("CLI page shows no ~/.axis default; flag defaults under the AXIS home were not rewritten")
	}
}

const wikiHiddenHeading = "\n## Hidden and removed commands\n"

func splitTopLevel(root *cobra.Command) (visible, hidden []*cobra.Command) {
	for _, c := range root.Commands() {
		if c.Name() == "help" {
			continue
		}
		if c.Hidden || c.Deprecated != "" {
			hidden = append(hidden, c)
		} else {
			visible = append(visible, c)
		}
	}
	return visible, hidden
}

func renderWikiCLI(root *cobra.Command) string {
	var b strings.Builder
	b.WriteString("# CLI reference\n\n")
	b.WriteString("Generated from the `axis` cobra command tree. Run `axis <command> --help` for the same text in a terminal.\n\n")
	fmt.Fprintf(&b, "Rendered for %s/%s. Paths under the AXIS home are shown as `~/.axis`.", runtime.GOOS, runtime.GOARCH)
	if files := wikiPlatformFiles(); len(files) > 0 {
		b.WriteString(" These files register commands only on some platforms, so their commands may be missing or differ elsewhere: " + strings.Join(files, ", ") + ".")
	}
	b.WriteString("\n\n")
	if root.Long != "" {
		b.WriteString("```text\n" + strings.TrimSpace(root.Long) + "\n```\n\n")
	}
	b.WriteString("## Global flags\n\n")
	writeWikiFlags(&b, root.PersistentFlags())

	visible, hidden := splitTopLevel(root)

	b.WriteString("## Commands\n\n")
	for _, g := range root.Groups() {
		var names []string
		for _, c := range visible {
			if c.GroupID == g.ID {
				names = append(names, fmt.Sprintf("[`%s`](#%s)", c.Name(), wikiAnchor(c.CommandPath())))
			}
		}
		if len(names) > 0 {
			fmt.Fprintf(&b, "- **%s:** %s\n", wikiTitle(g.Title), strings.Join(names, ", "))
		}
	}
	b.WriteString("\n")
	for _, c := range visible {
		writeWikiCommand(&b, c, false)
	}

	b.WriteString(wikiHiddenHeading + "\n")
	b.WriteString("Hidden commands still run but are left out of `axis --help`. Removed commands print what replaced them. Each is shown in full, with its subcommands.\n\n")
	for _, c := range hidden {
		writeWikiCommand(&b, c, true)
	}
	var hiddenChildren func(c *cobra.Command)
	hiddenChildren = func(c *cobra.Command) {
		for _, s := range c.Commands() {
			if s.Name() == "help" {
				continue
			}
			if s.Hidden || s.Deprecated != "" {
				writeWikiCommand(&b, s, true)
				continue
			}
			hiddenChildren(s)
		}
	}
	for _, c := range visible {
		hiddenChildren(c)
	}
	return b.String()
}

func writeWikiCommand(b *strings.Builder, c *cobra.Command, includeHidden bool) {
	if c.Name() == "help" {
		return
	}
	fmt.Fprintf(b, "### `%s`\n\n", c.CommandPath())
	if c.Short != "" {
		b.WriteString(wikiText(c.Short) + "\n\n")
	}
	if c.Deprecated != "" {
		b.WriteString("Deprecated: " + wikiText(c.Deprecated) + "\n\n")
	}
	b.WriteString("```text\n" + c.UseLine() + "\n```\n\n")
	if len(c.Aliases) > 0 {
		b.WriteString("Aliases: `" + strings.Join(c.Aliases, "`, `") + "`\n\n")
	}
	if long := strings.TrimSpace(c.Long); long != "" && long != strings.TrimSpace(c.Short) {
		b.WriteString("```text\n" + long + "\n```\n\n")
	}
	if ex := strings.TrimRight(c.Example, " \n"); ex != "" {
		b.WriteString("Examples:\n\n```text\n" + ex + "\n```\n\n")
	}
	writeWikiFlags(b, c.LocalFlags())

	var subs []string
	for _, s := range c.Commands() {
		if s.Name() == "help" || (!includeHidden && (s.Hidden || s.Deprecated != "")) {
			continue
		}
		subs = append(subs, fmt.Sprintf("[`%s`](#%s)", s.Name(), wikiAnchor(s.CommandPath())))
	}
	if len(subs) > 0 {
		b.WriteString("Subcommands: " + strings.Join(subs, ", ") + "\n\n")
	}
	for _, s := range c.Commands() {
		if !includeHidden && (s.Hidden || s.Deprecated != "") {
			continue
		}
		writeWikiCommand(b, s, includeHidden)
	}
}

func writeWikiFlags(b *strings.Builder, fs *pflag.FlagSet) {
	var rows []string
	fs.VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}
		name := "--" + f.Name
		if f.Shorthand != "" {
			name = "-" + f.Shorthand + ", " + name
		}
		def := wikiHomeDefault(f.DefValue)
		if def == "" || def == "[]" || def == "false" || def == "0" {
			def = ""
		} else {
			def = "`" + def + "`"
		}
		rows = append(rows, fmt.Sprintf("| `%s` | %s | %s | %s |", name, f.Value.Type(), strings.ReplaceAll(def, "|", `\|`), wikiCell(f.Usage)))
	})
	if len(rows) == 0 {
		return
	}
	b.WriteString("| Flag | Type | Default | Description |\n|---|---|---|---|\n")
	b.WriteString(strings.Join(rows, "\n") + "\n\n")
}

// wikiAnchor matches GitHub's heading anchors for "### `axis a b`": lower
// case, spaces to hyphens, backticks dropped.
func wikiAnchor(path string) string {
	return strings.ReplaceAll(strings.ToLower(path), " ", "-")
}

func wikiTitle(s string) string {
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		if w != "&" && w != "mcp" && w != "ai" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		} else if w != "&" {
			words[i] = strings.ToUpper(w)
		}
	}
	return strings.Join(words, " ")
}

// wikiText escapes "<" so GitHub does not drop placeholders such as <file>
// as unknown HTML.
func wikiText(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "<", "&lt;")
}

func wikiCell(s string) string {
	s = strings.ReplaceAll(wikiText(s), "\n", " ")
	return strings.ReplaceAll(s, "|", `\|`)
}

// wikiHomeDefault shows a flag default under the AXIS home as ~/.axis/...,
// so the page does not depend on who generated it.
func wikiHomeDefault(def string) string {
	home := persist.AxisDir()
	if home == "" || !strings.HasPrefix(def, home) {
		return def
	}
	rest := strings.TrimPrefix(def, home)
	if rest != "" && !strings.HasPrefix(rest, string(filepath.Separator)) {
		return def
	}
	return "~/.axis" + filepath.ToSlash(rest)
}

// wikiPlatformFiles lists non-test files in this package that register
// commands and build only on some platforms.
func wikiPlatformFiles() []string {
	matches, _ := filepath.Glob("*.go")
	var out []string
	for _, m := range matches {
		if strings.HasSuffix(m, "_test.go") {
			continue
		}
		b, err := os.ReadFile(m)
		if err != nil || !strings.Contains(string(b), "AddCommand(") {
			continue
		}
		constrained := strings.Contains(string(b), "//go:build ")
		for _, goos := range []string{"_linux.go", "_darwin.go", "_windows.go", "_other.go", "_unix.go"} {
			if strings.HasSuffix(m, goos) {
				constrained = true
			}
		}
		if constrained {
			out = append(out, "`cmd/axis/"+m+"`")
		}
	}
	sort.Strings(out)
	return out
}
