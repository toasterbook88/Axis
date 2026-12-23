# `hack/gen-wiki.go`: generate the GitHub wiki from the repo

Date: 2026-12-23. Base: `origin/main` 3123636.

## Problem

The GitHub wiki (`toasterbook88/axis.wiki`, master `c40a57b`, last edited 2026-07-15) is a
one-time DeepWiki export that nobody keeps in sync. It is 521 commits behind main. It documents
`axis chat` and `axis llm` as live commands, though `cmd/axis/chat.go` and `cmd/axis/llm.go` say
they were removed in v0.15. It lists 5 MCP tools where `internal/mcp` registers 27, and exit codes
0 to 6 where `cmd/axis/exit.go` defines 0 to 9. 1,070 of its citations have an empty href and 556
repo-relative links point at pages that do not exist. A hand fix would drift again, because nothing
checks the wiki against code.

The repo already treats code as the source of truth for docs (`docs/README.md`, and
`hack/verify-doc-facts.sh` in CI). The wiki should be output from the repo, not a second source.

## Non-goals

- No push to the wiki in this change. Publishing (a release job, or a manual run) is a later PR
  and needs the maintainer's approval for each push.
- No new `axis` command, flag, config key, route, MCP tool or output schema. The CLI page is
  rendered from the existing cobra tree inside a test, so the binary does not change.
- No rewrite of repo docs. Pages that are mirrored are copied as they stand.
- No GitHub Pages site. The same output could feed one later.
- The old DeepWiki pages are not handled here; the publish step decides whether they are archived.

## Design

Two pieces, both run from the module root.

1. `cmd/axis/wiki_cli_test.go`, `TestWikiCLIReference`. It walks `newRootCmd()` and renders one
   Markdown page: every visible command path in order with its `Use`, `Short`, `Long`, aliases,
   local flags and examples; global flags once; and a section listing hidden and deprecated
   commands with their one-line descriptions. Output is deterministic (cobra's order, no time
   stamps). When `AXIS_WIKI_CLI_OUT` is set the test writes the page there; otherwise it only
   renders it and checks the page is non-empty and names every visible top-level command. So it
   runs as an ordinary test in CI.

2. `hack/gen-wiki.go` (`//go:build ignore`, run with `go run hack/gen-wiki.go -out DIR`). It:
   - runs the test above to write `CLI-Reference.md`;
   - parses source with `go/parser` (no reflection, no build of the daemon) to write
     `Exit-Codes.md` (constants and line comments in `cmd/axis/exit.go`),
     `Configuration-Reference.md` (yaml-tagged fields of `config.Config` and `config.AIConfig`,
     expanding nested struct types, with the field's doc or line comment),
     `HTTP-API.md` (literal patterns passed to `mux.HandleFunc` in `internal/api`, marking routes
     wrapped in `withRequiredAuthSource`) and `MCP-Tools.md` (`mcpproto.NewTool` names and
     descriptions in `internal/mcp`, marking read-only tools by `WithReadOnlyHintAnnotation(true)`);
   - mirrors a fixed, reviewed list of repo docs, each to a named wiki page, with a banner naming
     the source path and the ref, and an "edit in the repo" link. Relative links to another
     mirrored doc become wiki page links; other relative links become
     `https://github.com/toasterbook88/axis/blob/<ref>/<path>` (`tree` for directories, `raw` for
     images); absolute URLs and in-page anchors are kept;
   - writes `Home.md`, `_Sidebar.md` and `_Footer.md`, grouping pages by Diátaxis type: Getting
     started, How-to guides, Reference, Explanation;
   - validates the output: every wiki-page link resolves to a generated page, no link has an empty
     target, every mirrored source exists. `-validate DIR` runs only this check on an existing
     directory.

   `-ref` sets the ref used in links and banners; the default is the exact tag at HEAD, else the
   short commit. Generated pages say they are generated and that wiki edits are overwritten.

The mirror list holds only docs that describe shipped behavior and changed since October 2026:
the operator quickstart, troubleshooting, machine output, daemon service, reservations,
architecture, lifecycle, doctrine, current state, and the runbooks. Plans, research, the white
paper, audits and the worklog stay in the repo.

CI: one step in `ci.yml` runs `hack/gen-wiki-tests.sh`, which generates into a temporary directory
and checks the result against code, then shows that `-validate` fails on a broken link.

## Alternatives

- Hand-fix the 43 pages: repeats July's state within weeks and copies repo docs by hand.
- Retire the wiki to one Home page that links `docs/`: cheapest and fully single-source, but loses
  a browsable CLI and config reference. It stays the fallback.
- `spf13/cobra/doc`: renders one file per command and pulls `go-md2man` into `go.sum` for the man
  page half. One page with anchors suits a wiki sidebar better and adds no dependency.
- A hidden `axis docs` command: would change the binary and is a feature under §8 for no user
  gain.
- Walk `axis <cmd> --help` output: depends on the help template, which is customised.

## Research

- GitHub Docs, [About wikis](https://docs.github.com/en/communities/documenting-your-project-with-wikis/about-wikis):
  wikis are a separate git repo, only the default branch is live, links between pages use the page
  name, about 5,000 files is the soft limit, and wikis are not indexed by search engines below 500
  stars. Page-name links are what the generator emits.
- [Diátaxis](https://diataxis.fr/): keep tutorials, how-to guides, reference and explanation apart.
  The Home page and sidebar follow those four groups.
- Write the Docs, [Docs as code](https://www.writethedocs.org/guide/docs-as-code/): docs live with
  the code, go through review and CI, and are published by automation.
- Prior art, the Go team's vscode-go: [`.github/workflows/wiki.yml`](https://go.googlesource.com/vscode-go/+/refs/heads/master/.github/workflows/wiki.yml)
  regenerates `docs/` and copies it over the wiki on push, one way, with the default token and
  `contents: write`. Its `docs/info.txt` calls `docs/` "the source of the ... wiki". This design
  follows the same direction and leaves the push to a later PR.
- Optimization: none applies. Generation is a few hundred milliseconds of parsing plus one
  `go test` run; it runs in CI only.

## Tests

- `TestWikiCLIReference` fails if a visible top-level command is missing from the page or a
  hidden command appears in the visible section.
- `hack/gen-wiki-tests.sh` generates into a temp directory and fails unless: every exit-code
  constant in `exit.go` appears in `Exit-Codes.md`; the MCP page lists as many tools as there are
  `s.AddTool(` calls; the HTTP page lists every `mux.HandleFunc` pattern; `axis chat` does not
  appear as a visible command; validation passes. It then appends a link to a missing page and
  requires `-validate` to fail.

## Review
