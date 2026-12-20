# Registration source in the agent tool list

## Problem

The interactive `/tools` table exposes tool availability and confirmation policy. A user cannot tell which entries were registered by an external MCP server.

## Design

Add a SOURCE column to the text table. Label entries with MCP registration metadata `mcp` and other entries `binary`, including the built-in search and call bridges. Here binary means registered inside the agent, including extensions registered directly by the host. Use membership of the exact catalog name in the existing registration map. Expose the result through a read-only agent method for this display. Keep the canonical TOOL NAME unchanged, including its server component. Only SOURCE excludes server keys.

## Non-goals

Do not change scope, execution, schema visibility, confirmation policy, JSON, or tool search. Keep deferred and auto-approval labels and ordering. The source says nothing about trust.

## Alternatives

Parsing tool names would mislabel local tools with similar names and cannot reliably recover server identifiers containing underscores.

## Research

[Registration](../../../internal/agent/tools_mcp.go) stores the exact name already used in [tool search](../../../internal/agent/deferred.go). A single map lookup per displayed row avoids another catalog or any network calls. This is a display change with no performance target.

## Tests

Verify exact source and name cells together on a registered MCP row with an underscored server key, an unregistered prefixed name, a built-in and both bridges. Check that a deferred row stays marked and an auto-approved row retains its label.

## Review

Kind: spec
Reviewer: prov_spec
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: e24c256e03a3e1d31892ff7022e1319b8c686527
Date: 2026-12-20
Verdict: approve-with-changes

1. [minor] Keep existing names intact. Limit the server key exclusion to SOURCE. Fixed in 640fba9.

Kind: diff
Reviewer: prov_diff
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 7817742372270806e564b1c960d498d1e7286968
Date: 2026-12-20
Verdict: revise

1. [major] Correct the table headers and assert row descriptions. Fixed in ef8f5217.
2. [minor] Exercise a locally registered name with an MCP-like prefix through the renderer. Fixed in eb0c9c6e.

Kind: diff
Reviewer: provenance_checked
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: eb0c9c6e81ee3ce4f2c31d5f4f44792a7fefd177
Date: 2026-12-20
Verdict: approve-with-changes

1. [minor] Check the entire source cell for both bridge tools. Fixed in a2d1b6c4.
