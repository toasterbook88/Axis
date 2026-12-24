# `hack/gen-wiki.go`: generate the GitHub wiki from the repo

Date: 2026-12-23. Base: `origin/main` 3123636.

## Problem

The GitHub wiki (`toasterbook88/axis.wiki`, master `c40a57b`, last edited 2026-07-15) is a
one-time DeepWiki export that nobody keeps in sync. It is 521 commits behind main. It documents
`axis chat` and `axis llm` as live commands, though `cmd/axis/chat.go` and `cmd/axis/llm.go` say
they were removed in v0.15. It lists 5 MCP tools where `internal/mcp` registers 27, and exit codes
0 to 6 where `cmd/axis/exit.go` defines 0 to 9. 1,070 of its citations have an empty href and over 550
repo-relative links point at pages that do not exist. A hand fix would drift again, because nothing
checks the wiki against code.

The repo already treats code as the source of truth for docs (`docs/README.md`, and
`hack/verify-doc-facts.sh` in CI). The wiki should be output from the repo, not a second source.

## Non-goals

- No push to the wiki in this change. Publishing (a release job, or a manual run) is a later PR
  and needs the maintainer's approval for each push. That PR also decides how a tag checkout gets
  its tags so `-ref` resolves to the tag.
- No new `axis` command, flag, config key, route, MCP tool or output schema. The CLI page is
  rendered from the existing cobra tree inside a test, so the binary does not change.
- No rewrite of repo docs. Pages that are mirrored are copied as they stand.
- No GitHub Pages site. The same output could feed one later.
- The HTTP page covers `axis serve` only. The `/mcp` endpoint of `axis mcp serve --transport http`
  is a separate server; it is covered by the `axis mcp serve` flags on the CLI page.
- Reference pages show only what code states. Config keys without a doc comment get an empty
  description, and required keys (checked by `Validate`, not tags) are not marked; each section
  links the repo's commented example file instead. Backfilling field comments is a later docs PR.
  The exit constants get line comments in this PR, because seven of ten had none.
- The old DeepWiki pages are not handled here; the publish step decides whether they are archived.

## Design

Two pieces, both run from the module root.

1. `cmd/axis/wiki_cli_test.go`, `TestWikiCLIReference`. It walks `newRootCmd()` and renders one
   Markdown page: every visible command path in cobra's order with its `Short`, `Use` line,
   aliases, `Long`, examples and its own flags (local and persistent ones it defines, such as
   `axis mesh --format`); root's global flags once; then a "Hidden and removed
   commands" section that renders in full every hidden or deprecated command whose ancestors are
   visible, with all its descendants (`axis mcp serve` is live under the hidden `axis mcp`;
   `axis model managed-serve` is hidden under a visible parent).
   - Escaping: `Use` lines, `Long` and examples go in fenced blocks; text outside code has `<`
     escaped and table cells escape `|`, so placeholders such as `<file>` survive.
   - Determinism: a flag default under the AXIS home (`persist.AxisDir()`) is shown as
     `~/.axis/...`, so the page carries neither the runner's home nor a temp path.
   - Platform: the page states the GOOS/GOARCH it was rendered on and lists the `cmd/axis` files
     that register commands only on some platforms (file suffix or `//go:build` line), so a
     Linux-only command such as `axis model apply` is marked.
   When `AXIS_WIKI_CLI_OUT` is set the test writes the page there; otherwise it only renders and
   checks it, so it runs as an ordinary test in CI.

2. `hack/gen-wiki.go` (`//go:build ignore`, run with `go run hack/gen-wiki.go -out DIR`). It:
   - runs the test above as `go test ./cmd/axis -run '^TestWikiCLIReference$' -count=1` with
     `HOME` pointed at a fresh temp directory and `AXIS_HOME` empty, keeping `GOCACHE`,
     `GOMODCACHE` and `GOPATH` from `go env`, like `hack/hermetic-go-test.sh`;
   - parses source with `go/parser` (no reflection) to write:
     - `Exit-Codes.md`: constants and line comments in `cmd/axis/exit.go`;
     - `Configuration-Reference.md`: yaml-tagged fields, nested types expanded, `yaml:"-"`
       skipped, with doc or line comments, for `~/.axis/nodes.yaml` (`config.Config`), `ai.yaml`
       (`config.AIConfig`), `terminals.yaml` (`terminals.HostPolicy`) and `capabilities.yaml`
       (the `capability` policy file), each noting whether unknown keys are rejected, decided by
       whether that file's own loader function (`decodeStrict`, `decodeStrictAI`,
       `ParseHostPolicy`, `LoadPolicies`) calls `KnownFields(true)`;
     - `HTTP-API.md`: literal `HandleFunc` patterns in `internal/api` plus those in the
       `internal/a2a` functions that `internal/api` calls (`ServeTasks`, `ServeCard`). Auth is
       one of: none; bearer token (`withAuthSource`, open only on a Unix socket with no token
       configured); bearer token always (`withRequiredAuthSource`). For a2a routes the class
       comes from the wrapper `internal/api` passes in. Routes registered by
       `registerPprofRoutesSource` are marked "only with `axis serve --pprof`"; the generator
       fails if that function disappears. Only `/health`, `/healthz` and the agent card may come
       out unwrapped; any other unwrapped route, or a wrapper the parser cannot see, fails
       generation rather than being published as open;
     - `MCP-Tools.md`: `NewTool` names and descriptions in `internal/mcp`, marking read-only
       tools by `WithReadOnlyHintAnnotation(true)`;
   - mirrors a fixed, reviewed list of repo docs, each to a named wiki page, with a banner naming
     the source path and the ref, and an "edit in the repo" link to the file on `main` (GitHub
     cannot edit at a tag). Relative links to another
     mirrored doc become wiki page links (fragment kept); other relative links become
     `https://github.com/toasterbook88/axis/blob/<ref>/<path>` (`tree` for directories, `raw` for
     images); absolute URLs and in-page anchors are kept. A relative link to a path that does not
     exist, or one that leaves the repo, fails generation. Fenced code is not rewritten;
   - writes `Home.md`, `_Sidebar.md` and `_Footer.md`, grouping pages by Diátaxis type: Getting
     started, How-to guides, Reference, Explanation;
   - validates the output: every wiki-page link, inline or reference-style, resolves to a
     generated page, every `#anchor` (in-page or cross-page) matches a heading under GitHub's slug
     rules exactly (closing `#`s dropped, no case folding), no link target is empty,
     and no two pages share a name, compared without case. `-validate DIR` runs only this check on an existing directory.

   `-out` must not already hold `.md` files, so stale pages cannot be validated or published
   as current. `-ref` sets the ref used in links and banners; the default is the exact tag at HEAD, else the
   short commit. Generated pages say they are generated and that wiki edits are overwritten.

The mirror list holds only docs that describe shipped behavior and changed since October 2026:
the operator quickstart, troubleshooting, machine output, daemon service, reservations,
architecture, lifecycle, doctrine, current state, and the 14 runbooks. Plans, research, the
white paper, audits and the worklog stay in the repo. An entry can carry a `hold` reason, which
leaves it out entirely (no page, no link). The quickstart and troubleshooting pages were held
at first: a review on 2026-12-23 found steps in both that fail on v0.36.0. The docs change that
fixed the steps deleted both `hold` fields. Deleting the field publishes the page.

CI and local: `hack/gen-wiki-tests.sh` runs as a step in `ci.yml` and in `hack/ci-preflight.sh`.

## Alternatives

- Hand-fix the 43 pages: repeats July's state within weeks and copies repo docs by hand.
- Retire the wiki to one Home page that links `docs/`: cheapest and fully single-source, but loses
  a browsable CLI and config reference. It stays the fallback.
- `spf13/cobra/doc`: `GenMarkdown` can write one stream, but the package adds go-md2man and
  blackfriday module hashes to `go.sum`, and its output (SEE ALSO blocks, an auto-generated
  footer) needs post-processing anyway. It would also print the runner's home directory in flag defaults.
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
  `contents: write`. At commit 866878e its
  [`docs/info.txt`](https://go.googlesource.com/vscode-go/+/866878e3ea9ad05e567edb6ee639adb8859d5465/docs/info.txt)
  read "This directory contains the source of the github.com/golang/vscode-go/wiki." This design
  follows the same direction and leaves the push to a later PR.
- Optimization: none applies. Generation is a few hundred milliseconds of parsing plus one
  `go test` run; it runs in CI only.

## Tests

Expected values in the shell checks come from `grep` over the source, not from the generator's
parser, so a parser bug cannot agree with itself.

- `TestWikiCLIReference` walks the whole tree and fails if:
  - a visible command at any depth lacks a heading in the visible section;
  - a hidden or deprecated command, or any descendant of one, has a heading in the visible
    section or lacks one in the hidden section (headings, not substrings: the root `Long` mentions
    `axis chat`);
  - a non-hidden local flag is missing under its command's heading;
  - a global flag is missing from the global section or listed more than once;
  - on Linux, the platform note does not name `cmd/axis/model_apply_linux.go`.
- `TestWikiCLIReferenceDeterministic` renders under two different `AXIS_HOME` values and once
  with `AXIS_HOME` empty and a different `HOME`, and fails unless the pages are identical and
  contain none of those directories.
- `hack/gen-wiki-tests.sh` generates into a temp directory and fails unless:
  - every exit-code constant in `exit.go` has a row;
  - the MCP page lists as many tools, and as many read-only tools, as `internal/mcp` registers;
  - the HTTP page lists every `HandleFunc` pattern in `internal/api` and `internal/a2a`, marks the
    pprof routes as always requiring a token and `--pprof` only, marks the agent card and health
    routes as open, and the a2a send route as bearer;
  - every yaml key in `internal/config` (except `-`) appears on the config page, all four file
    sections exist, and each file's unknown-keys note matches whether its loader function's body
    (read with `sed`, not the parser) calls `KnownFields(true)`;
  - the visible part of the CLI page has no `axis chat` or `axis llm` heading and has `axis agent`;
  - every rewritten `blob`/`tree`/`raw` path exists in the repo, no relative `.md` link remains,
    and the mirrored `docs/current-state.md` links to other mirrored docs as `Page#fragment`;
  - held docs produce no page, and every page except Home, sidebar and footer carries a banner.
  It then requires `-validate` to pass on the untouched output and on a link to a closed ATX
  heading, and to fail on a link to a missing page, a link to a missing anchor, an empty link, a
  reference-style link to a missing page and two pages differing only in case; and generation
  into a directory that already holds pages to be refused.

## Review

Kind: spec
Reviewer: fresh-context subagent
Model: Anthropic Claude
Base: 31236366a3e459584f64822a146e7e2d567f7504
Head: 2f22164ff0e2edb6285d91200dcc6dc2e0d324df
Date: 2026-12-23
Verdict: revise

1. [major] CLI flag defaults carry the runner's HOME, so output is not deterministic and can leak a path. Fixed in ef3183a.
2. [major] HTTP extraction misses the a2a routes and misstates auth. Fixed in ef3183a.
3. [major] Tests do not fail when the config page, CLI flags or link rewriting break. Fixed in ef3183a and 790800b.
4. [minor] CLI page depends on GOOS and does not say so. Fixed in ef3183a.
5. [minor] New gate missing from hack/ci-preflight.sh. Fixed in ef3183a.
6. [minor] Escaping of Markdown-hostile command text unspecified. Fixed in ef3183a.
7. [minor] Hidden axis mcp reduced to a one-liner. Fixed in ef3183a.
8. [minor] Config page covers 2 of 4 operator YAML files. Fixed in ef3183a.
9. [minor] cobra/doc alternative misstated. Fixed in ef3183a.

Questions:
- Should the HTTP page cover the /mcp endpoint of axis mcp serve? verified: it is a separate server; listed as a non-goal in ef3183a and covered on the MCP and CLI pages.
- How does gen-wiki.go run the test? verified: the design now fixes the invocation with a temp HOME and AXIS_HOME and -count=1 (ef3183a).
- Are page-name collisions rejected? verified: validation now fails on duplicate page names (ef3183a).
- Does a tag checkout fetch tags so -ref pins to the tag? open: belongs to the later publish PR, recorded under Non-goals.

Kind: spec
Reviewer: fresh-context subagent
Model: Anthropic Claude
Base: 31236366a3e459584f64822a146e7e2d567f7504
Head: 7d8031a9275253a4ce0db6124b1c2a8d0f073459
Date: 2026-12-23
Verdict: approve-with-changes

1. [major] Tests do not fail when flags, nested hidden commands, the platform note or the unknown-keys note break. Fixed in 5fea687 and 790800b.
2. [minor] -validate has only negative tests. Fixed in 5fea687 and 790800b.
3. [minor] Comment-sourced pages are mostly blank and cannot state required keys. Fixed in 790800b for exit codes; declined for field comments and required keys: backfilling 58 field comments is a separate docs change, recorded under Non-goals in 5fea687, and each config section links its commented example file, as gen-wiki-tests.sh run at 790800b shows.
4. [minor] Research and non-goal text claim coverage the design does not provide. Fixed in 5fea687.

Questions:
- Is the visible-section check a heading check? verified: TestWikiCLIReference and gen-wiki-tests.sh match "### `axis chat`" headings, stated in 5fea687.
- Does the edit link target main? verified: the banner links edit/main, stated in 5fea687.
- Are case-only page-name collisions rejected? verified: generation compares names without case (790800b).
- Are expected counts computed independently of the parser? verified: gen-wiki-tests.sh greps the source, stated in 5fea687.

Kind: diff
Reviewer: fresh-context subagent A
Model: Anthropic Claude
Base: 31236366a3e459584f64822a146e7e2d567f7504
Head: 0970d2dfcb14ad1504705c3b0a52e7f7308619b9
Date: 2026-12-23
Verdict: approve-with-changes

1. [major] CLI page drops persistent flags defined on subcommands, and the test cannot see it. Fixed in d8063ee.
2. [minor] Unknown-keys note is per package, not per loader, and the gate shares the heuristic. Fixed in d8063ee.
3. [minor] Route auth defaults to none when the handler is not an inline wrapper call. Fixed in d8063ee.
4. [minor] -validate misses reference-style links and mis-slugs closed ATX headings. Fixed in d8063ee.

Questions:
- Does the GitHub wiki slug anchors like github.com Markdown, and does it fold case? open: needs a push to a wiki, which waits for the maintainer; the validator now matches exactly, the stricter choice (d8063ee).
- Does generating into a non-empty -out leave stale pages? verified: generation now refuses a directory that already holds .md files (d8063ee).
- Is a second diff review planned? verified: diff review B is recorded below.

Kind: diff
Reviewer: fresh-context subagent B
Model: Anthropic Claude
Base: 31236366a3e459584f64822a146e7e2d567f7504
Head: 0970d2dfcb14ad1504705c3b0a52e7f7308619b9
Date: 2026-12-23
Verdict: approve-with-changes

1. [major] Inner go test runs under a throwaway HOME and loses the Go module and build caches. Fixed in d8063ee.
2. [minor] Unknown-keys note is decided per package, so the test cannot fail for nodes.yaml or ai.yaml. Fixed in d8063ee.
3. [minor] -validate skips case-only collisions and reference-style links. Fixed in d8063ee.

Questions:
- Could a flag default built from os.UserHomeDir outside the AXIS home leak HOME? verified: TestWikiCLIReferenceDeterministic now renders with a different HOME too (d8063ee).
- Does -out into a non-empty directory keep stale pages? verified: generation refuses it (d8063ee).
- Do GitHub wiki anchors match without regard to case? open: needs a push to a wiki; the validator now matches exactly (d8063ee).
