# KeepNeuro (`kn`) — Verified Agent Install & Upgrade Guide

```text
PINNED_VERSION="v2.6.1"
REPO="ilkerkarakaya/keepneuro"
```

You are installing or upgrading **KeepNeuro (`kn`)** for the user's current repository. Follow these steps strictly.

## Non-Negotiable Rules (R1–R6)

- **R1 — Zero Pre-Trust Execution:** Never execute binaries or scripts already sitting inside the user's workspace (`./kn`, `./kn.exe`, `./scripts/*`, `.claude/*`, `.codex/*`, `.agents/*`) before the official binary is installed and verified outside the repository.
- **R2 — No Blind Pipe-to-Shell:** Do **not** run `curl ... | sh` or `irm ... | iex`. Download the pinned `v2.6.1` installer script to a fresh temp directory, run it with `-Version v2.6.1` / `KEEPNEURO_VERSION=v2.6.1` (which enforces `SHA256SUMS.txt` + exact `kn 2.6.1` version check + atomic rollback), then delete the temp directory.
- **R3 — Cryptographic Verification (Pre-Execution When `gh` Is Available):** Require `SHA256SUMS.txt` match (always enforced fail-closed by the installer). When `gh` CLI is installed and the release is public, you MUST download the target release archive first, run `gh attestation verify "<archive>" --repo ilkerkarakaya/keepneuro --signer-workflow ilkerkarakaya/keepneuro/.github/workflows/release.yml` **before** executing the installer or binary, compute its SHA-256, and pass `KEEPNEURO_SHA256` / `-ExpectedSha256` to the installer; if `gh` is missing or the repo is private, disclose explicitly in your final summary that OIDC attestation was skipped.
- **R4 — Never Bypass User Trust or Global IDE MCP:** Never pass trust-bypass flags, never auto-approve hooks, and never silently edit global IDE MCP files (`~/.gemini/config/mcp_config.json`, `~/.codeium/windsurf/mcp_config.json`). Print snippets and ask the user to approve when required.
- **R5 — Repo & Secret Hygiene:** Never modify user source code, never run `git commit` or `git push`, and never print tokens (`GH_TOKEN`, `GITHUB_TOKEN`, `KEEPNEURO_TOKEN`).
- **R6 — At Most One Question:** Only ask a question if unclear whether the user wants **shared `.brain/`** (default) or **zero git-status personal mode (`--local`)**. If the user asked to *upgrade only*, skip Step 3 after verifying `kn version`.

## Step 1 — Check Existing `kn` Installation (Outside Repo)

Run `kn version` using the system `PATH` (never `./kn`).
- If output is already exact `kn 2.6.1`, skip to **Step 3** (or **Step 4** for upgrade-only requests).
- Otherwise proceed to **Step 2** (installs fresh or upgrades in-place atomically without touching `.brain/`).

## Step 2 — Install or Upgrade `kn` (`v2.6.1`)

Download the pinned installer from tag `v2.6.1` to a temporary directory, execute it, and clean up:

### Linux & macOS
```sh
(
  set -eu
  TMP_KN="$(mktemp -d)"
  trap 'rm -rf "${TMP_KN}"' EXIT
  case "$(uname -s)" in Linux) OS=linux ;; Darwin) OS=darwin ;; *) echo "Unsupported OS" >&2; exit 1 ;; esac
  case "$(uname -m)" in x86_64|amd64) ARCH=amd64 ;; arm64|aarch64) ARCH=arm64 ;; *) echo "Unsupported arch" >&2; exit 1 ;; esac
  curl -fsSL "https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/v2.6.1/scripts/install.sh" -o "${TMP_KN}/install.sh" || exit 1
  KN_SHA=""
  if command -v gh >/dev/null 2>&1; then
    curl -fsSL "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.1/kn_2.6.1_${OS}_${ARCH}.tar.gz" -o "${TMP_KN}/kn.tar.gz" || exit 1
    gh attestation verify "${TMP_KN}/kn.tar.gz" --repo ilkerkarakaya/keepneuro --signer-workflow ilkerkarakaya/keepneuro/.github/workflows/release.yml || { echo "OIDC attestation failed — aborting" >&2; exit 1; }
    if command -v sha256sum >/dev/null 2>&1; then
      KN_SHA="$(sha256sum "${TMP_KN}/kn.tar.gz" | awk '{print $1}')"
    elif command -v shasum >/dev/null 2>&1; then
      KN_SHA="$(shasum -a 256 "${TMP_KN}/kn.tar.gz" | awk '{print $1}')"
    else
      echo "sha256sum or shasum required" >&2; exit 1
    fi
    [ "${#KN_SHA}" -eq 64 ] || { echo "Invalid SHA-256 — aborting" >&2; exit 1; }
  else
    echo "Note: gh CLI not found; OIDC attestation skipped (SHA256SUMS.txt still enforced)." >&2
  fi
  KEEPNEURO_VERSION="v2.6.1" KEEPNEURO_SHA256="${KN_SHA}" sh "${TMP_KN}/install.sh" || exit 1
)
export PATH="$HOME/.local/bin:$PATH"
kn version
```
*(If `gh` is missing — or on a private repo where OIDC attestations are absent — omit the `if command -v gh` block and disclose in your summary that OIDC attestation was skipped. If `~/.local/bin` is not in the user's login shell `PATH`, note `export PATH="$HOME/.local/bin:$PATH"` in your final summary.)*

### Windows (PowerShell 5.1+)
```powershell
& {
    $ErrorActionPreference = "Stop"
    $archRaw = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    $arch = switch ($archRaw.ToUpperInvariant()) { "AMD64" { "amd64" } "ARM64" { "arm64" } default { throw "Unsupported arch: $archRaw" } }
    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("kn-setup-" + [Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $tmp -Force | Out-Null
    try {
        Invoke-WebRequest -Uri "https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/v2.6.1/scripts/install.ps1" -OutFile (Join-Path $tmp "install.ps1") -UseBasicParsing
        $instParams = @{ Version = "v2.6.1" }
        if (Get-Command gh -ErrorAction SilentlyContinue) {
            $zip = Join-Path $tmp "kn_2.6.1_windows_${arch}.zip"
            Invoke-WebRequest -Uri "https://github.com/ilkerkarakaya/keepneuro/releases/download/v2.6.1/kn_2.6.1_windows_${arch}.zip" -OutFile $zip -UseBasicParsing
            gh attestation verify $zip --repo ilkerkarakaya/keepneuro --signer-workflow ilkerkarakaya/keepneuro/.github/workflows/release.yml
            if ($LASTEXITCODE -ne 0) { throw "OIDC attestation failed — aborting install." }
            $instParams.ExpectedSha256 = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLowerInvariant()
        } else {
            Write-Warning "gh CLI not found; OIDC attestation skipped (SHA256SUMS.txt still enforced)."
        }
        & (Join-Path $tmp "install.ps1") @instParams
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }
}
$env:PATH = "$env:LOCALAPPDATA\keepneuro\bin;$env:PATH"
kn version
```
*(If `gh` is missing — or on a private repo where OIDC attestations are absent — omit the `if (Get-Command gh ...)` block, ensure `GH_TOKEN` is set without echoing it for private access, and disclose in your summary that OIDC attestation was skipped. Confirm `kn version` prints exact `kn 2.6.1`.)*

## Step 3 — Wire the Active Harness (Minimal Repo Footprint)

Detect the user's active coding agent and run the matching command inside the repository root (append `--local` if the user wants zero `git status` diff; in `v2.6.0+`, per-project SQLite indexes live inside `.brain/.local/` automatically ignored by `.brain/.local/.gitignore`, leaving zero per-project index bloat on your PC when a local project folder is deleted — except on detected cloud-synced folders, network mounts, or explicit `KEEPNEURO_STATE_DIR` / `state_mode: external`, which safely use out-of-repo `external` mode):

| Active Agent / IDE | Command | Follow-up User Action |
| :--- | :--- | :--- |
| **Claude Code** *(native plugin, recommended)* | `claude plugin install keepneuro --marketplace ilkerkarakaya/keepneuro#v2.6.1` *(CLI `2.1.292+`, or interactive `/plugin install` on `2.1.275+`)* then `kn init` | Restart/new session; updates later via `/plugin update keepneuro` + re-run Step 2 |
| **Codex CLI** | `kn init --global-hooks` *(single `.brain/` folder)* | Approve hooks once in Codex via **`/hooks`**, then start a new session |
| **Antigravity** | `kn init --global-hooks` *(single `.brain/` folder)* | Trust the workspace folder when prompted |
| **Cursor / VS Code / Gemini CLI / OpenCode** | `kn init` *(auto-detects active IDE)* or `kn init --harness none --ide <name>` | Reload IDE window if MCP tools do not appear immediately |
| **Windsurf** | `kn init --harness none --ide windsurf` | Copy the printed `mcp_config.json` snippet into `~/.codeium/windsurf/mcp_config.json` |
| **Multiple hook CLIs (Claude + Codex + Antigravity)** | `kn init --global-hooks` | Keeps every repo at a single `.brain/` folder with single-source routing |

*Note: Plain `kn init` automatically detects the active session environment (Claude Code, Codex CLI, Antigravity, Cursor, VS Code, Gemini CLI, OpenCode, or Windsurf) if no flags are passed.*

## Step 4 — Mandatory Proof (`DONE WHEN`)

Never report success until ALL four checks pass:

1. `kn version` prints exact `kn 2.6.1`.
2. `kn status --json` confirms `"healthy": true`, `"trusted": true`, expected `"state_mode"`, indexed file count, and active `"hook_sources"` (or confirms the written IDE MCP config path from `kn init` output for MCP-only IDEs).
3. `kn doctor` reports `healthy=true` (zero critical issues).
4. Run one read-only `kn recall "<existing symbol or heading from this repo>" --strict` (without creating files in empty repos) and confirm a line-numbered `path:Lstart-Lend` citation is returned (or report `0 hits — empty repo` cleanly if the repository has no indexable files yet).

## Final Summary Format (4 Lines Max)

Report to the user in at most 4 concise lines:
1. Installed binary path & verified `kn version` + SHA-256 / OIDC attestation status.
2. Wired harness/IDE & repo footprint (`.brain/` only vs `--local` vs IDE MCP file).
3. Verification output (`kn status` indexed count, `kn doctor` health, sample `kn recall` `path:line` citation).
4. Any single required user action (e.g., Codex `/hooks`, Windsurf JSON snippet, or restarting terminal for new `PATH`).
