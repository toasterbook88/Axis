#!/usr/bin/env bash
# gen-wiki-tests.sh — regression checks for hack/gen-wiki.go.
#
# Generates the wiki into a temporary directory, checks the generated
# reference pages against the source they claim to describe, then shows
# that -validate rejects a broken page link and a missing anchor.
# Design: docs/superpowers/specs/2026-12-23-wiki-generator-design.md
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

out="$(mktemp -d "${TMPDIR:-/tmp}/axis-wiki.XXXXXX")"
trap 'rm -rf "$out"' EXIT

fail() { printf 'gen-wiki-tests: %s\n' "$1" >&2; exit 1; }

go run hack/gen-wiki.go -out "$out/wiki" -ref test-ref >/dev/null 2>"$out/gen.log" || { cat "$out/gen.log" >&2; fail "generation failed"; }

mcp_src=(); for f in internal/mcp/*.go; do [[ "$f" == *_test.go ]] || mcp_src+=("$f"); done
api_src=(); for f in internal/api/*.go internal/a2a/*.go; do [[ "$f" == *_test.go ]] || api_src+=("$f"); done
cfg_src=(); for f in internal/config/*.go; do [[ "$f" == *_test.go ]] || cfg_src+=("$f"); done

# Exit codes: every constant in exit.go has a row.
while IFS= read -r c; do
  grep -qF "| \`$c\` |" "$out/wiki/Exit-Codes.md" || fail "Exit-Codes.md missing $c"
done < <(grep -oE '^\s+Exit(OK|Err[A-Za-z]+)\s+=' cmd/axis/exit.go | grep -oE 'Exit[A-Za-z]+')

# MCP tools: one row per s.AddTool registration.
want="$(grep -h 's\.AddTool(' "${mcp_src[@]}" | wc -l | tr -d ' ')"
got="$(grep -cE '^\| `[a-z0-9_]+` \| (yes|no) \|' "$out/wiki/MCP-Tools.md")"
[[ "$got" == "$want" ]] || fail "MCP-Tools.md lists $got tools; internal/mcp registers $want"
ro_want="$(grep -h 'WithReadOnlyHintAnnotation(true)' "${mcp_src[@]}" | wc -l | tr -d ' ')"
ro_got="$(grep -cE '^\| `[a-z0-9_]+` \| yes \|' "$out/wiki/MCP-Tools.md")"
[[ "$ro_got" == "$ro_want" ]] || fail "MCP-Tools.md marks $ro_got read-only; internal/mcp marks $ro_want"

# HTTP routes: every literal HandleFunc pattern in internal/api and
# internal/a2a has a row.
while IFS= read -r p; do
  grep -qF "| \`$p\` |" "$out/wiki/HTTP-API.md" || fail "HTTP-API.md missing route $p"
done < <(grep -hoE 'HandleFunc\("[^"]+"' "${api_src[@]}" | sed -E 's/HandleFunc\("//; s/"$//' | sort -u)

# Auth labels follow the wrapper: required-auth routes say so and are
# marked --pprof only; the public agent card and health routes are open; the
# a2a task routes take the bearer wrapper internal/api passes in.
while IFS= read -r p; do
  grep -qF "| \`$p\` | bearer token, always | only with \`axis serve --pprof\` |" "$out/wiki/HTTP-API.md" \
    || fail "HTTP-API.md does not mark $p as always requiring a token, --pprof only"
done < <(grep -hoE 'HandleFunc\("[^"]+", withRequiredAuthSource' "${api_src[@]}" | sed -E 's/HandleFunc\("//; s/",.*//' | sort -u)
for p in /.well-known/agent-card.json /health /healthz; do
  grep -qF "| \`$p\` | none |" "$out/wiki/HTTP-API.md" || fail "HTTP-API.md does not mark $p as open"
done
grep -qF '| `/a2a/v1/message:send` | bearer token (' "$out/wiki/HTTP-API.md" \
  || fail "HTTP-API.md does not mark /a2a/v1/message:send as bearer"

# Config: every yaml key in internal/config (except "-") appears as the last
# segment of some key on the page, and all four files have a section.
cfg_page="$out/wiki/Configuration-Reference.md"
while IFS= read -r k; do
  grep -qE "^\| \`([^\`]*[].])?$k\` \|" "$cfg_page" || fail "Configuration-Reference.md missing yaml key $k"
done < <(grep -hoE 'yaml:"[^",]+' "${cfg_src[@]}" | sed 's/yaml:"//' | grep -v '^-$' | sort -u)
grep -qF '| `nodes[].ssh_user` |' "$cfg_page" || fail "Configuration-Reference.md missing nodes[].ssh_user"
for f in nodes.yaml ai.yaml terminals.yaml capabilities.yaml; do
  grep -qF "## \`~/.axis/$f\`" "$cfg_page" || fail "Configuration-Reference.md missing the $f section"
done
# The unknown-keys note follows each file's own loader function: rejected
# when that function's body calls KnownFields(true).
for entry in nodes.yaml:internal/config:decodeStrict ai.yaml:internal/config:decodeStrictAI \
    terminals.yaml:internal/terminals:ParseHostPolicy capabilities.yaml:internal/capability:LoadPolicies; do
  IFS=: read -r f dir fn <<<"$entry"
  body="$(for g in "$dir"/*.go; do [[ "$g" == *_test.go ]] || sed -n "/^func $fn(/,/^}/p" "$g"; done)"
  [[ -n "$body" ]] || fail "loader $fn for $f not found in $dir"
  want=ignored
  if grep -qF 'KnownFields(true)' <<<"$body"; then want=rejected; fi
  note="$(sed -n "/^## \`~\/.axis\/$f\`/,/^## /p" "$cfg_page" | grep -oE 'Unknown keys are [a-z]+' | head -1)"
  [[ "$note" == "Unknown keys are $want" ]] || fail "$f note says '$note'; its loader $fn means $want"
done

# CLI: removed commands appear only after the hidden heading.
visible="$(sed '/^## Hidden and removed commands$/q' "$out/wiki/CLI-Reference.md")"
for removed in chat llm; do
  if grep -qF "### \`axis $removed\`" <<<"$visible"; then
    fail "CLI-Reference.md shows removed \`axis $removed\` as a visible command"
  fi
done
grep -qF '### `axis agent`' <<<"$visible" || fail "CLI-Reference.md missing axis agent"

# Mirrored docs: rewritten repo links resolve, and links between mirrored docs
# keep their fragment as Page#fragment.
while IFS= read -r p; do
  [[ -e "$p" ]] || fail "a rewritten link points at $p, which is not in the repo"
done < <(grep -ohE 'github\.com/toasterbook88/axis/(blob|tree|raw)/test-ref/[^)# ]*' "$out"/wiki/*.md \
  | sed -E 's#.*/test-ref/##' | sort -u)
grep -qE '\]\(Reservations#[a-z0-9-]+\)' "$out/wiki/Current-State.md" \
  || fail "Current-State.md links to reservations.md fragments are not Reservations#fragment"
if grep -qE '\]\([^)#:]*\.md(#[^)]*)?\)' "$out"/wiki/*.md; then
  fail "a wiki page still has a relative .md link"
fi

# Held docs produce no page.
while IFS= read -r held; do
  [[ ! -e "$out/wiki/$held.md" ]] || fail "$held is held in hack/gen-wiki.go but was generated"
done < <(grep -oE 'name: "[^"]+",.*hold: "' hack/gen-wiki.go | sed -E 's/name: "([^"]+)".*/\1/')

# Mirrored docs: links point at the given ref, and every page has a banner.
grep -qF '/blob/test-ref/' "$out/wiki/Home.md" || fail "Home.md links do not use -ref"
for f in "$out"/wiki/*.md; do
  case "$(basename "$f")" in Home.md|_Sidebar.md|_Footer.md) continue ;; esac
  grep -qE '^> (Generated by|Mirrored from) ' "$f" || fail "$(basename "$f") has no source banner"
done

# -validate must accept the untouched output, then reject a link to a missing
# page, a link to a missing anchor and an empty link.
go run hack/gen-wiki.go -validate "$out/wiki" >/dev/null || fail "-validate rejected the generated output"
cp -R "$out/wiki" "$out/bad1"
printf '\n[gone](No-Such-Page)\n' >>"$out/bad1/Home.md"
if go run hack/gen-wiki.go -validate "$out/bad1" >/dev/null 2>&1; then
  fail "-validate accepted a link to a missing page"
fi
cp -R "$out/wiki" "$out/bad2"
printf '\n[gone](CLI-Reference#no-such-heading)\n' >>"$out/bad2/Home.md"
if go run hack/gen-wiki.go -validate "$out/bad2" >/dev/null 2>&1; then
  fail "-validate accepted a link to a missing anchor"
fi
cp -R "$out/wiki" "$out/bad3"
printf '\n[empty]()\n' >>"$out/bad3/Home.md"
if go run hack/gen-wiki.go -validate "$out/bad3" >/dev/null 2>&1; then
  fail "-validate accepted an empty link"
fi

cp -R "$out/wiki" "$out/bad4"
printf '\nSee [gone][g].\n\n[g]: No-Such-Page\n' >>"$out/bad4/Home.md"
if go run hack/gen-wiki.go -validate "$out/bad4" >/dev/null 2>&1; then
  fail "-validate accepted a reference-style link to a missing page"
fi
cp -R "$out/wiki" "$out/bad5"
cp "$out/bad5/Doctrine.md" "$out/bad5/doctrine.md"
if go run hack/gen-wiki.go -validate "$out/bad5" >/dev/null 2>&1; then
  fail "-validate accepted two pages that differ only in case"
fi
cp -R "$out/wiki" "$out/ok2"
printf '\n## Closed heading ##\n\n[back](#closed-heading)\n' >>"$out/ok2/Exit-Codes.md"
go run hack/gen-wiki.go -validate "$out/ok2" >/dev/null 2>&1 || fail "-validate rejected a link to a closed ATX heading"

# Generating into a directory that already holds pages is refused.
if go run hack/gen-wiki.go -out "$out/wiki" -ref test-ref >/dev/null 2>&1; then
  fail "gen-wiki wrote into a directory that already held pages"
fi

echo "gen-wiki-tests: ok"
