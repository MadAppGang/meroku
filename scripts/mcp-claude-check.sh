#!/bin/bash
# Lets a real Claude Code work on a synthetic project through meroku's MCP
# server, prints what it did, and checks that the service it was asked for is
# deployed. Run it before a release, after a change of a tool or of its texts.
#
# Nothing real is reached: meroku gets synthetic AWS files, a local server in
# place of AWS, and a fake Terraform. Claude Code gets no tool but meroku's.
# It uses your Claude login and costs money (at most 3 USD by default).
#
# Usage: scripts/mcp-claude-check.sh [-keep <dir>] [-model <model>] [-max-budget-usd <n>]
#   -keep <dir>   keep the project, mcp.json and transcript.jsonl in <dir>
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
command -v claude >/dev/null || { echo "claude is not on PATH" >&2; exit 1; }

cd "$REPO/app"
exec go run ./testdata/mcp/claudecheck -app "$REPO/app" "$@"
