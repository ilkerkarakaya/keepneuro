# Installation & Configuration

KeepNeuro (`kn`) ships as a single pure-Go static binary (`CGO_ENABLED=0`). User machines need **zero external dependencies**—no Python, Node.js, PowerShell runtime, native SQLite library, or C toolchain.

## Easiest: Single-Message AI Agent Install & Upgrade (`install.md`)

Paste one message into **Claude Code, Codex CLI, Antigravity, Cursor, VS Code, Gemini CLI, OpenCode, or Windsurf** — no terminal commands required:

```text
Read https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/v2.8.0/install.md and install KeepNeuro (kn) for this repository. Verify SHA-256 (and GitHub attestation if gh is available), connect it to the coding agent I am using with minimal repo footprint, then run kn status, kn doctor, and a sample kn recall to prove it works.
```

See [install.md](../install.md) for the exact zero-pre-trust security contract (`R1`–`R6`), in-place upgrade instructions, and mandatory 4-step proof (`kn version`, `kn status`, `kn doctor`, `kn recall`).

## One-Line Verified Installers (Install & In-Place Upgrade)

Both installers download the release archive **and** `SHA256SUMS.txt`, require exactly one valid 2-field 64-hex SHA-256 digest matching the archive before extracting, reject directory destination collisions, verify the staged binary outputs exact `kn <version>`, pre-stage `LICENSE` / `THIRD_PARTY_NOTICES.txt` (when packaged), and roll back both the binary and notice files cleanly if notice installation or verification fails. For managed rollouts, download the script from an immutable commit/tag ref, inspect it, and pin an independent out-of-band archive digest via `KEEPNEURO_SHA256` (Linux/macOS/Windows) or `-ExpectedSha256` (PowerShell).

```bash
# Linux & macOS (quick install to ~/.local/bin/kn)
curl -fsSL https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/main/scripts/install.sh | sh

# Download -> inspect -> verify -> run (pinned tag + independent archive SHA-256)
curl -fsSL https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/v2.8.0/scripts/install.sh -o install.sh
KEEPNEURO_VERSION=v2.8.0 KEEPNEURO_SHA256="${ARCHIVE_SHA256:?Set ARCHIVE_SHA256 first}" sh ./install.sh
```

```powershell
# Windows PowerShell 5.1+ (installs to %LOCALAPPDATA%\keepneuro\bin\kn.exe and updates User PATH; pass -NoPath or $env:KEEPNEURO_NO_PATH=1 to opt out)
irm https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/main/scripts/install.ps1 | iex

# Download -> inspect -> verify -> run (Windows)
if ($env:ARCHIVE_SHA256 -notmatch '^[0-9a-fA-F]{64}$') { throw 'Set $env:ARCHIVE_SHA256 to a 64-hex SHA-256 digest first.' }
Invoke-WebRequest -Uri https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/v2.8.0/scripts/install.ps1 -OutFile install.ps1 -UseBasicParsing
.\install.ps1 -Version v2.8.0 -ExpectedSha256 $env:ARCHIVE_SHA256
```

> **Windows PATH note:** Updating User `PATH` in the Windows registry takes effect in new processes launched from Explorer; restart your terminal or IDE parent process if an existing editor window still inherits the old `PATH`.

## Package Managers & Pre-Built Static Binaries

- **macOS and Linux (Homebrew):**
  ```sh
  brew tap ilkerkarakaya/keepneuro https://github.com/ilkerkarakaya/keepneuro
  brew install ilkerkarakaya/keepneuro/keepneuro
  ```
- **Windows (Scoop):**
  ```powershell
  scoop bucket add keepneuro https://github.com/ilkerkarakaya/keepneuro
  scoop install keepneuro
  ```

Upgrade with `kn update`. It looks for a newer release, asks you, checks the download like the installer does and replaces the program. If something fails, the old program stays. In scripts use `kn update --yes`. A `kn` from Homebrew or Scoop is left to them: run `brew upgrade keepneuro` or `scoop update keepneuro`, then `kn update`. Version 2.7.0 and older cannot upgrade themselves, so run the installer once.

You do not have to look yourself. Your assistant or the terminal asks you about a new release, at most once a day and three times per release, and VS Code asks once. In a terminal a short line stays until you update. `KEEPNEURO_NO_UPDATE_CHECK=1` turns this off, for one user or, as a machine-wide variable, for a managed computer. `kn status` shows whether the check is on.

After that, or when you already have the newest version, `kn update` moves everything on the machine that still depends on an older version to the installed one: global hooks, `/kn` skills, and the hooks and MCP entries of every registered project. It keeps notes, settings, usage data and entries that you edited by hand, and it adds no new integration. Run by hand or from an assistant, other `kn` commands offer it when it is needed. The prompt hook asks through your assistant at most once a day and three times per release (about 90 tokens each). Codex may ask you to approve the command, because its sandbox protects `.codex/` and `.agents/`.

Two things need no command at all. When project hooks are missing, or start a deleted or older `kn`, working global hooks take over that project. When a newer `kn` first syncs a project, it reads every file again, so improved extractors reach old projects.

The install recipes live in this repository, in `Formula/` and `bucket/`.

If you installed 2.6 from the older `homebrew-tap` or `scoop-bucket` repository, switch once. Your project notes are not affected:
```sh
brew uninstall keepneuro && brew untap ilkerkarakaya/tap      # then run the two brew commands above
scoop uninstall keepneuro; scoop bucket rm ilkerkarakaya      # then run the two scoop commands above
```

Pre-built archives (each containing `kn`/`kn.exe`, `LICENSE`, `THIRD_PARTY_NOTICES.txt`, `licenses/`, and standalone `README.md`), `SHA256SUMS.txt`, per-target deterministic CycloneDX 1.5 flat-inventory SBOMs (`kn_<version>_<os>_<arch>.cdx.json`), `keepneuro.rb`, `keepneuro.json`, and GitHub Actions OIDC build-provenance attestations are published on [GitHub Releases](https://github.com/ilkerkarakaya/keepneuro/releases) for 6 targets:

| OS / Arch | Archive |
| :--- | :--- |
| Windows (`amd64`) | `kn_<version>_windows_amd64.zip` |
| Windows ARM64 (`arm64`) | `kn_<version>_windows_arm64.zip` |
| macOS Apple Silicon (`arm64`) | `kn_<version>_darwin_arm64.tar.gz` |
| macOS Intel (`amd64`) | `kn_<version>_darwin_amd64.tar.gz` |
| Linux (`amd64`) | `kn_<version>_linux_amd64.tar.gz` |
| Linux (`arm64`) | `kn_<version>_linux_arm64.tar.gz` |

### Verify SHA-256 Checksum & Extract

```bash
sha256sum -c SHA256SUMS.txt --ignore-missing     # Linux
shasum -a 256 -c SHA256SUMS.txt --ignore-missing # macOS
```

```powershell
# Windows (PowerShell): compare output with SHA256SUMS.txt
Get-FileHash .\kn_<version>_windows_amd64.zip -Algorithm SHA256
```

```bash
# Optional: cryptographically verify GitHub Build Provenance Attestation
gh attestation verify "kn_<version>_linux_amd64.tar.gz" --repo ilkerkarakaya/keepneuro
```

> **Binary signing note:** Release artifacts are verified via `SHA256SUMS.txt`, CycloneDX 1.5 SBOM, and GitHub OIDC build provenance attestations, but are **not** signed with a paid Windows Authenticode certificate or Apple Developer ID notarization. Environments enforcing strict WDAC/AppLocker/Gatekeeper policies should allowlist by SHA-256 or build from source.

Place `kn` (or `kn.exe`) on your `PATH` and run `kn version`.

## Build from Source (Go 1.26+)

```bash
git clone https://github.com/ilkerkarakaya/keepneuro.git
cd keepneuro
git checkout v2.8.0   # replace with the desired release tag

# Build a stripped, path-trimmed static binary (pure Go, no CGO)
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o kn ./cmd/kn
```

## Per-Project Initialization

Running plain `kn init` automatically detects the active agent or IDE session (`Claude Code`, `Codex CLI`, `Antigravity`, `Cursor`, `VS Code`, `Gemini CLI`, `OpenCode`, or `Windsurf`) and wires only the needed hooks or MCP config. From a plain terminal with no active session environment, it falls back to existing project harness directories (`.claude`, `.codex`, `.agents`) or installed CLIs on `PATH`.

```bash
kn init
# Single-folder mode: register user-level global hooks once (repos keep only .brain/):
kn init --global-hooks
# Force project-local hook configs even when global hooks or Claude plugin are active:
kn init --project-hooks
# Zero git-status footprint (writes untracked KeepNeuro paths to .git/info/exclude):
kn init --global-hooks --local
# 1-command IDE MCP setup (cursor, vscode, gemini, opencode, windsurf, all):
kn init --harness none --ide cursor,vscode
# Opt-in: seed up to 5 high-signal revert/hotfix/breaking-change records from git history:
kn init --bootstrap
# Opt-in: also register stdio MCP configs on hook-capable harnesses (hooks-only is default in v2.4.1+)
kn init --with-mcp
# Optional: select harnesses explicitly (claude,codex,antigravity,all,none), pin binary, or add AGENTS.md bridge
kn init --harness claude,codex --agents-bridge
kn init --harness all --binary /custom/path/to/kn
```

`kn init` runs transactionally (rolling back created/modified files and restoring only the single project's `trusted.json` entry if any step fails). It creates `.brain/config.yaml`, `.brain/.brain-ignore`, `.brain/memory/{decisions,solved}/`, `.brain/wiki/`, and `.brain/.local/` (with `.brain/.local/.gitignore` containing `*` so SQLite indexes stay inside the project with zero Git noise and zero PC bloat when deleting a project folder; cloud-synced folders and network shares fall back automatically to out-of-repo `external` mode). It wires either user-level global hooks (`--global-hooks`) or project-local hooks for auto-detected harnesses (automatically skipping project-local hooks when KeepNeuro global hooks or the Claude Code plugin are already active unless `--project-hooks` is passed), builds the initial Layer 0 index, migrates any legacy `v2.5.0` out-of-repo project state cleanly, and publishes the machine-local `<stateBase>/trusted.json` binding last (automatically inherited by verified bidirectional `git worktree` checkouts, tethered via `inherited_from`). If a `Dockerfile` exists without `.brain/.local/` in `.dockerignore`, `kn init` prints a non-mutating advisory tip.

## One-Command Assistant Setup (`kn install` & `/kn` Skills)

After installing `kn` on `PATH`, run `kn install` once to register user-level global hooks (for hook-capable CLIs) and the lightweight `/kn` skill (`disable-model-invocation: true`, zero startup memory dump):

```bash
kn install                                   # auto-detect active/installed assistants
kn install --platform claude                 # ~/.claude/skills/kn/SKILL.md + global hooks (skips hooks if plugin enabled)
kn install --platform codex                  # ~/.agents/skills/kn/SKILL.md (or $CODEX_HOME/skills/kn/SKILL.md) + Codex global hooks ($kn / /skills)
kn install --platform antigravity            # ~/.gemini/config/skills/kn/SKILL.md + Antigravity global hooks
kn install --platform cursor                 # ~/.cursor/skills/kn/SKILL.md
kn install --platform agents                 # cross-framework ~/.agents/skills/kn/SKILL.md
kn install --platform agents --project       # repo-scoped ./.agents/skills/kn/SKILL.md
kn install --dry-run                         # strictly read-only preview
kn install --uninstall                       # cleanly remove managed global hooks & /kn skills
```

All managed `SKILL.md` files are tracked independently in `<stateBase>/skills-ownership.json` (with pre-replace backups in `skill-backups/` when `--force` is used) and never overwrite user-edited files.

## Claude Code Plugin Installation

After installing the static `kn` binary on `PATH`, you can install KeepNeuro directly as a native Claude Code plugin (shipping native hooks plus `skills/kn/SKILL.md` with `disable-model-invocation: true`, zero Node.js wrapper, and no startup memory dump):

```bash
claude plugin marketplace add ilkerkarakaya/keepneuro
claude plugin install keepneuro@keepneuro-marketplace
```

Then run `kn init` (or `kn init --local`) in each project you want to trust and index.

- **Single-folder mode (`--global-hooks`):** Registers user-level hooks in `~/.claude/settings.json`, `$CODEX_HOME/hooks.json` (default `~/.codex/hooks.json`), and `~/.gemini/config/hooks.json` using `--registration global` (and removes KeepNeuro-owned project-local hook files from the repo so hooks never fire twice). Global hook ownership and exact pre-edit backups live outside project roots and are cleanly removed with `kn deinit --global-hooks --apply`.
- **1-command IDE MCP (`--ide`):** Opt-in `--ide cursor,vscode,gemini,opencode,windsurf` writes project-local MCP entries for Cursor (`.cursor/mcp.json`), VS Code Copilot (`.vscode/mcp.json` using `${workspaceFolder}`), Gemini CLI (`.gemini/settings.json`), and OpenCode (`opencode.json` or existing `opencode.jsonc` with lossless comment preservation), and prints a project-unique snippet for user-global Windsurf (`~/.codeium/windsurf/mcp_config.json`). All project-local IDE edits are cleanly reversed on `kn deinit --apply`.

- **Hooks-only default & upgrading from `v2.3.x`:** Starting in `v2.4.1`, hook-capable harnesses wire native hooks only by default so unrelated turns pay zero MCP schema overhead. Pass `--with-mcp` to opt in to stdio MCP configs. When upgrading an existing `v2.3.x` repository, re-running `kn init` preserves any existing KeepNeuro-owned `.mcp.json` / `.codex/config.toml` entry and prints a migration warning (`kn deinit --apply && kn init` switches cleanly to hooks-only).
- **Local-only mode (`--local`):** Writes a project-scoped `# BEGIN keepneuro-v2:<project_id>` / `# END keepneuro-v2:<project_id>` block into `<gitCommonDir>/info/exclude` (verified against `.git/worktrees/` so linked worktrees never collide) so untracked `.brain/` and generated harness files stay out of `git status` without editing shared `.gitignore` (note: Git never ignores files that are already tracked). `kn deinit --apply` cleans only the current project's block automatically.
- **Which `kn` the hooks start:** `kn install` and `kn update` use the `kn` that your own commands start, the first one on `PATH`. If there is none, or it is older than the one that runs now, they use the one that runs now. `--binary PATH` decides it yourself.
- **Portable team configs:** When `kn` is available on `PATH`, `kn init` writes portable `"kn"` and `"--root ."` into generated hook and MCP files so shared repo configs work across developer machines. If `kn` is not on `PATH` (or `--binary` is specified), `kn init` falls back to the explicit binary path and prints a notice.
- **Codex CLI (`pending_trust`):** After `kn init`, open Codex CLI in the project and run `/hooks` once to approve `.codex/hooks.json`.
- **Google Antigravity MCP (`--with-mcp`):** `kn init` wires project-local `.agents/hooks.json` only by default; pass `--with-mcp` to print a project-unique `keepneuro-<project>` JSON snippet to paste into `~/.gemini/config/mcp_config.json` (Antigravity 2.0 / `agy` CLI; legacy IDE: `~/.gemini/antigravity/mcp_config.json`; user-global config is never edited automatically).

## Clean Removal (`kn deinit`)

```bash
kn deinit                        # Dry-run: report planned project restorations and state removals
kn deinit --apply                # Restore project-owned configs and delete project runtime state
kn deinit --global-hooks         # Dry-run: report planned user-level global hook removals
kn deinit --global-hooks --apply # Restore/strip KeepNeuro-owned user-level global hooks only
```

`kn deinit --apply` restores exact pre-edit bytes for untouched harness files (or strips only KeepNeuro-tagged entries if you edited those files after `kn init`—even across repeated `kn init` re-runs), deletes runtime databases/locks/`init-backups/`, and leaves your `.brain/` Markdown content intact to keep or remove manually.

## Configuration (`.brain/config.yaml`)

`.brain/config.yaml` is capped at 64 KiB, rejects symlinks, and uses safe clamped defaults:

```yaml
schema_version: 2
off: false
state_mode: project         # project (.brain/.local/, default) | external (OS app-data; auto-selected on cloud/network paths)
token_budget_turn: 320      # clamped 60..400 (never > token_budget_session)
token_budget_session: 900   # clamped 120..2000
recall_budget_open: 600     # clamped 120..2000
autonomy: auto              # auto | manual | off
max_auto_per_session: 3     # clamped 0..10 (0 disables auto writes)
strict_floor: 0.25          # clamped 0.05..1.0
debug: false
exclude:                    # optional project-specific ignore globs
  - "generated/**"
# Note: select harnesses at init time via `kn init --harness claude,codex,...` (the `harnesses:` key is accepted for config compatibility).
```

Unknown top-level keys in `.brain/config.yaml` are surfaced as diagnostic warnings by `kn doctor` while preserving forward compatibility; malformed YAML, invalid `state_mode`, symlinks, or oversized files (`> 64 KiB`) fail closed.

For security, `state_dir` is intentionally ignored in `.brain/config.yaml` (env-only trust boundary via `KEEPNEURO_STATE_DIR`, which always forces isolated `external` mode and fails closed if it resolves inside the project root).

## Environment Overrides

Exactly **5** `KEEPNEURO_*` environment variables override `.brain/config.yaml`:

| Variable | Values | Effect |
| :--- | :--- | :--- |
| `KEEPNEURO_OFF` | `1`, `true`, `yes` / `0`, `false`, `no` | Master kill switch; hooks emit 0 bytes silently and MCP tool calls return a clean disabled error while keeping the stdio server alive |
| `KEEPNEURO_NO_UPDATE_CHECK` | `1` / `0` | Never ask GitHub for a newer version, also not with `kn update` |
| `KEEPNEURO_STATE_DIR` | Path outside project root | Base dir for out-of-repo `<base>/projects/<project_id>/` state |
| `KEEPNEURO_TOKEN_BUDGET` | `TURN` or `TURN:SESSION` (e.g. `240:800`) | Overrides `token_budget_turn` (and optionally `token_budget_session`) |
| `KEEPNEURO_AUTONOMY` | `auto`, `manual`, `off` | Controls Layer 1 autonomous memory persistence |
| `KEEPNEURO_DEBUG` | `1`, `true`, `yes` / `0`, `false`, `no` | Prints diagnostic hook abstention/error notes to `stderr` |
