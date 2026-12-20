# Harness Adapters & MCP Contracts

KeepNeuro integrates natively with **Claude Code**, **Codex CLI**, and **Google Antigravity (`agy`)**, and exposes a standard **MCP `stdio`** server (`kn_recall`, plus opt-in `--allow-write` `kn_remember`) and an optional `<= 40`-token `AGENTS.md` bridge for every other MCP-capable editor or CLI.

When `kn` is available on `PATH`, `kn init` emits portable project commands (`kn hook <harness> <event> --root .`), or with `--global-hooks` registers user-level hooks (`~/.claude/settings.json`, `$CODEX_HOME/hooks.json`, `~/.gemini/config/hooks.json`) using `--registration global` so `kn hook` automatically resolves the nearest trusted ancestor root (stopping at untrusted `.git` or `.brain/` boundaries, user home, and filesystem roots). Single-source routing (stored in machine-local `<stateBase>/trusted.json` in default `project` mode, or `<stateDir>/hook-sources.json` in `external` mode) selects which registration (`project`, `global`, or `plugin`) delivers output and queues events per harness (and automatically hands Claude routing back to an enabled plugin when `kn deinit --global-hooks --apply` removes global hooks). Note that routing controls delivery rather than preventing the host CLI from spawning registered hook processes. All hooks run under a **250 ms** internal hook deadline (fail-open on timeout), verify machine-local trust + OS file-identity bindings before `sql.Open`, and emit zero stdout (exit `0`) on miss, error, timeout, or `KEEPNEURO_OFF=1`.

## Claude Code

**Managed files:** `.claude/settings.local.json` by default *(plus `.mcp.json` when `--with-mcp` is passed; both tracked in `ownership.json`)*.

- Hooks are merged under `hooks.{UserPromptSubmit,PostToolUse,PostToolUseFailure,Stop}` with `"id": "keepneuro-v2"`.
- Matchers: `PostToolUse` uses `Edit|Write|MultiEdit|NotebookEdit|Bash`; `PostToolUseFailure` uses `Bash`.
- By default (`v2.4.1+`), `kn init` wires hooks only to avoid per-turn MCP tool-schema overhead on unrelated prompts. Pass `--with-mcp` to register `mcpServers.keepneuro` in `.mcp.json` (preserving any pre-existing user-owned `keepneuro` entry with a warning). When re-running `kn init` after upgrading from `v2.3.x`, an existing KeepNeuro-owned `.mcp.json` entry is preserved with a migration warning rather than silently deleted.

| Event | Stdin Fields Used | Stdout Wire Format / Side Effect |
| :--- | :--- | :--- |
| `UserPromptSubmit` | `session_id`, `turn_id`, `prompt`, `cwd` | Extracts sanitized Lock 3 rule candidates in memory (never persisting raw prompts); on hit emits `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"..."}}` (empty on miss/abstention) |
| `PostToolUse` | `tool_name`, `tool_input`, `tool_response`, `exit_code`, `error`, `is_interrupt`, `session_id`, `cwd` | Queues sanitized write-path or verified passing test command (rejecting non-zero/ambiguous `tool_response`) into `pending-events.jsonl`; on write tools, emits at most one compact (`<= 60` tok) `Fix-Guard` / `Drift` notice per `(session, record)` only when a pinned canonical `evidence_hashes` file's disk SHA changed (empty stdout otherwise) |
| `PostToolUseFailure` | `tool_name`, `tool_input`, `error`, `exit_code`, `is_interrupt` | Ignores interrupts; queues sanitized failure + error summary; runs SQL-filtered `solved`-only recall (`>= 1.8x` margin) and emits `hookSpecificOutput` with `hookEventName: "PostToolUseFailure"` |
| `Stop` / `SessionEnd` | — | Spawns detached background `kn sync --bg` (empty stdout) |

## Codex CLI

**Managed files:** `.codex/hooks.json` by default *(plus `.codex/config.toml` fenced with `# BEGIN keepneuro-v2` / `# END keepneuro-v2` when `--with-mcp` is passed)*.

- Hooks are merged under `hooks.{UserPromptSubmit,PostToolUse,Stop}` with `"id": "keepneuro-v2"`; `PostToolUse` uses matcher `Bash|apply_patch`.
- On Windows, Codex CLI executes `.codex/hooks.json` commands via PowerShell (`pwsh.exe` / `powershell.exe -NoProfile -Command`). When `kn` is on `PATH` and `--root .` is portable, `kn init` emits `kn hook codex <event> --root .`; when an explicit/absolute binary path is pinned on Windows, `kn init` emits PowerShell call-operator syntax (`& 'C:\path\to\kn.exe' hook codex <event> --root '.'`). On Linux/macOS, POSIX single-quoting is used for pinned paths.
- `kn init` reports `codex status: pending_trust`; approve project hooks once inside Codex via `/hooks` (or pass `--trust --dangerously-bypass-hook-trust` for non-interactive `codex exec` runs).
- Pass `--with-mcp` to also write the fenced `[mcp_servers.keepneuro]` block in `.codex/config.toml` (pre-existing user-defined `[mcp_servers.keepneuro]` blocks outside KeepNeuro markers are preserved with a warning). When upgrading from `v2.3.x`, an existing KeepNeuro-owned block is left intact with a migration warning.

```toml
# BEGIN keepneuro-v2
[mcp_servers.keepneuro]
command = "kn"
args = ["mcp", "--root", "."]
# END keepneuro-v2
```

| Event | Stdin Fields Used | Stdout Wire Format / Side Effect |
| :--- | :--- | :--- |
| `UserPromptSubmit` | `session_id`, `turn_id`, `prompt`, `cwd` | Evaluates Lock 3 rule candidate in memory; on hit emits `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"..."}}` |
| `PostToolUse` | `tool_name`, `tool_input`, `tool_response`, `command`, `exit_code`, `error`, `changed_paths` | Parses write/`apply_patch` paths and shell exit codes; queues pass/fail/edit events with error summary; on shell failure emits SQL-filtered `solved`-only `hookSpecificOutput` (`hookEventName: "PostToolUse"`); on `apply_patch` edits to SHA-changed pinned evidence emits at most one compact (`<= 60` tok) `Fix-Guard` / `Drift` notice per `(session, record)` |
| `Stop` | — | Spawns detached background `kn sync --bg` (empty stdout) |

## Google Antigravity (`agy`)

**Managed file:** `.agents/hooks.json` (keyed under top-level `"keepneuro-v2"`).

- `kn init` wires hooks only by default and **never** edits user-global `~/.gemini/config/mcp_config.json` (or legacy `~/.gemini/antigravity/mcp_config.json`). Pass `--with-mcp` to print a project-unique `mcpServers.keepneuro-<project>` JSON snippet for opt-in registration across multiple projects.

| Event | Stdin Fields Used | Stdout Wire Format / Side Effect |
| :--- | :--- | :--- |
| `PreInvocation` | `conversationId`, `lastUserInput`, `invocationNum`, `userTurnSeq` / `user_turn_seq`, `initialNumSteps`, `workspacePath` / `workspacePaths` | Accepts turn-1 `initialNumSteps: 0` (`agy-step-0`); fails closed if `invocationNum > 1` or both `userTurnSeq` and `initialNumSteps` are omitted/negative; on hit emits `{"injectSteps":[{"systemMessage":{"systemMessage":"..."}}]}` |
| `PostToolUse` | `toolCall.{name,args}` or `toolName`/`toolInput`, `exitCode`, `error` | Observe/queue only using narrowed write/shell matcher (`write_file|edit_file|...|run_command|bash`); skips read-only tools and **never** emits `overwriteResult` or stdout |
| `Stop` | `fullyIdle`, `continuationActive`, `terminationReason` | **Never** emits `decision: "continue"`; triggers background `kn sync --bg` only when `fullyIdle && !continuationActive` and reason is not `continue`/`tool_call` |

## MCP `stdio` Server (`kn mcp`) & IDE Config Matrix

Run `kn mcp --root <project-dir>` over standard `stdio` for Cursor, VS Code Copilot, OpenCode, Gemini CLI, or any MCP client.

- **Default tool exposed (1 tool, minimal schema footprint):** `kn_recall`
  - `query` (`string`, required): search query for verified project knowledge and memory (runs open-mode retrieval with active ignore + live SHA-256 freshness checks; excludes `superseded`/`deprecated` records by default).
  - `budget_tokens` (`int`, optional): estimated token cap, hard-capped at **600**.
  - `max_hits` (`int`, optional): default `3`, max `8`.
  - Output is emitted as a single compact JSON `TextContent` block (zero `StructuredContent` duplication, no output-schema bloat), enforcing **<= 600 estimated tokens** on the full serialized `CallToolResult` wire JSON. Note: on a trusted linked `git worktree` whose `index.sqlite3` has not been built yet, the first `kn_recall` call may bootstrap that worktree's local state index.
- **Opt-in write tool (`kn mcp --allow-write`):** additionally exposes `kn_remember` (`kind`, `title`, `body`, `tags`, `scope`, `evidence`), enforcing active ignore rules on cited evidence paths, the full security firewall, and incremental indexing.
- **Trust & kill-switch checks:** MCP tool calls refuse untrusted projects (`kn init` required) and `KEEPNEURO_OFF=1` with an error while keeping the `stdio` server process alive cleanly.

### 1-Command Setup (`kn init --ide`) & Copy-Paste IDE Configurations

Run `kn init --ide cursor,vscode,gemini,opencode,windsurf` (or `--ide all` for project-local IDEs) to automatically merge and ownership-track project MCP configs (all cleanly reversible via `kn deinit --apply`), or copy-paste manually below:

**Cursor (`.cursor/mcp.json`):**
```json
{
  "mcpServers": {
    "keepneuro": {
      "command": "kn",
      "args": ["mcp", "--root", "."]
    }
  }
}
```

**VS Code Copilot (`.vscode/mcp.json`):**
```json
{
  "servers": {
    "keepneuro": {
      "type": "stdio",
      "command": "kn",
      "args": ["mcp", "--root", "${workspaceFolder}"]
    }
  }
}
```

**Gemini CLI (`.gemini/settings.json`):**
```json
{
  "mcpServers": {
    "keepneuro": {
      "command": "kn",
      "args": ["mcp", "--root", "."]
    }
  }
}
```

**OpenCode (`opencode.json`):**
```json
{
  "mcp": {
    "keepneuro": {
      "type": "local",
      "command": ["kn", "mcp", "--root", "."],
      "enabled": true
    }
  }
}
```

**Google Antigravity (`~/.gemini/config/mcp_config.json` — legacy IDE: `~/.gemini/antigravity/mcp_config.json`):**
```json
{
  "mcpServers": {
    "keepneuro-my-project": {
      "command": "kn",
      "args": ["mcp", "--root", "/absolute/path/to/project"]
    }
  }
}
```

**Windsurf (`~/.codeium/windsurf/mcp_config.json` — printed by `kn init --ide windsurf`):**
```json
{
  "mcpServers": {
    "keepneuro-my-project-a1b2c3": {
      "command": "kn",
      "args": ["mcp", "--root", "/absolute/path/to/project"]
    }
  }
}
```

### Optional `AGENTS.md` Bridge (`<= 40` Tokens)

For harnesses without native hooks, pass `--agents-bridge` to `kn init` to append a fenced pointer block to `AGENTS.md`:

```markdown
<!-- keepneuro-v2:start -->
Project memory: call `kn_recall` or `kn recall`.
<!-- keepneuro-v2:end -->
```

## Assistant Skills (`kn install`)

`kn install` registers the embedded canonical `skills/kn/SKILL.md` (`name: kn`, `disable-model-invocation: true`) into user-level or `--project` skill directories (`claude`, `codex`, `antigravity`, `cursor`, `vscode`, `gemini`, `opencode`, `windsurf`, `agents`, `all`) and wires global hooks for hook-capable CLIs (automatically skipping Claude global hooks when the native plugin is active). Managed skills are tracked independently in `<stateBase>/skills-ownership.json` (never colliding with JSON hook ownership in `global-ownership.json`), are excluded from retrieval indexing by default, and are cleanly removed or restored by `kn install --uninstall`, `kn deinit --global-hooks --apply`, or `kn deinit --apply`.

## Ownership Tracking & Byte-Accurate Restoration

Every project file edited by `kn init` is recorded in machine-local `<metaDir>/ownership.json` (`<stateBase>/meta/<project_id>/` in default project mode, or `<stateDir>/` in external mode — NEVER inside the repository) with `path`, `pre_hash`, `managed_by: "keepneuro-v2"`, `block_marker` with `|post=<sha256>`, and `updated_at`, and its exact pre-edit bytes are archived in `<metaDir>/init-backups/<pre_hash>.bak` (mode `0600`).

When you run `kn deinit --apply`:
1. If a managed file still matches its recorded `post` hash, KeepNeuro restores the exact pre-edit bytes from `init-backups/`.
2. If you edited the file after `kn init` (even if you later re-ran `kn init`), KeepNeuro preserves your edits by stripping only KeepNeuro-tagged JSON entries or fenced blocks, deletes files that KeepNeuro originally created from scratch, removes newly emptied `.claude/`, `.codex/`, `.agents/` directories, and strips any `--local` block from `.git/info/exclude`.
3. Project runtime files in `.brain/.local/` (`index.sqlite3*`, `usage.sqlite3*`, `pending-events.jsonl`, `auto-journal.json`, locks, and `.brain/.local/.gitignore`), the project's entry in `<stateBase>/trusted.json` (or worktree revocation), and `<metaDir>/` (`ownership.json`, `init-backups/`) are removed while your portable `.brain/memory/` and `.brain/wiki/` Markdown content remains untouched.

## Live 3-Harness Visibility Canaries

End-to-end visibility tests against real Claude Code, Codex CLI, and Antigravity CLIs live behind the `canary` build tag so standard `go test ./...` never invokes paid or live harness sessions:

```bash
# Compile-check canary suite without running live harnesses
go test -tags=canary -c ./tests/canary

# Execute live harness visibility canaries locally
KEEPNEURO_RUN_CANARY=1 go test -tags=canary -v ./tests/canary/...
```
