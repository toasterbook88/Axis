# Registration source in the agent tool list

## Problem

The interactive `/tools` table exposes tool availability and confirmation policy. A user cannot tell which entries were registered by an external MCP server.

## Design

Add a SOURCE column to the text table. Label entries with MCP registration metadata `mcp` and other entries `binary`, including the built-in search and call bridges. Here binary means registered inside the agent, including extensions registered directly by the host. Use membership of the exact catalog name in the existing registration map. Expose the result through a read-only agent method for this display. Do not emit server keys.

## Non-goals

Do not change scope, execution, schema visibility, confirmation policy, JSON, or tool search. Keep deferred and auto-approval labels and ordering. The source says nothing about trust.

## Alternatives

Parsing tool names would mislabel local tools with similar names and cannot reliably recover server identifiers containing underscores.

## Research

[Registration](../../../internal/agent/tools_mcp.go) stores the exact name already used in [tool search](../../../internal/agent/deferred.go). A single map lookup per displayed row avoids another catalog or any network calls. This is a display change with no performance target.

## Tests

Verify a registered MCP row, an unregistered prefixed name, a built-in and both bridges. Check that a deferred row stays marked and an auto-approved row retains its label.
