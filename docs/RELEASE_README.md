# KeepNeuro (`kn`) — Standalone Release Archive

Local, SHA-256-verified project memory, autonomous memory lifecycle, and deterministic consistency checking for AI coding agents (Claude Code, Codex CLI, Antigravity, and MCP clients).

## Contents of This Archive

- `kn` (or `kn.exe` on Windows) — single static Go binary (`CGO_ENABLED=0`)
- `LICENSE` — KeepNeuro MIT license
- `THIRD_PARTY_NOTICES.txt` — consolidated copyright, license, and notice texts (normalized LF line endings) for all statically linked components in this target binary
- `licenses/` — per-component third-party license and notice files (normalized LF line endings)

## Verify Before Installing

Verify the archive SHA-256 checksum against `SHA256SUMS.txt` from the same GitHub Release:

```sh
# Linux
sha256sum -c SHA256SUMS.txt --ignore-missing

# macOS
shasum -a 256 -c SHA256SUMS.txt --ignore-missing
```

For public GitHub Releases (`v2.5.0+`), you can also verify the GitHub Actions OIDC build provenance attestation:

```sh
gh attestation verify "kn_2.6.0_linux_amd64.tar.gz" --repo ilkerkarakaya/keepneuro
```

> Release binaries are published with SHA-256 checksums, per-target CycloneDX 1.5 SBOMs, and public GitHub Actions OIDC build provenance. Platform Authenticode and Apple Developer ID notarization are not currently applied.

## Install to PATH

- **Linux / macOS:** Move `kn` into `~/.local/bin` or `/usr/local/bin` (ensure `chmod 755 kn`).
- **Windows:** Move `kn.exe` into `%LOCALAPPDATA%\keepneuro\bin` and add that folder to your User `PATH`.

Verify installation:

```sh
kn version
```

## Quick Start

Inside any repository you trust:

```sh
kn init
kn status
kn recall "your question or identifier"
```

- Using **Codex CLI**? Approve the project/global hooks once with `/hooks`.
- Want zero tracked git footprint? Use `kn init --local` (hides untracked managed paths in `.git/info/exclude`; combine with `--global-hooks` to keep only `.brain/` inside the repo).
- Clean removal at any time: `kn deinit --apply`.

## Documentation & Security

- Repository & full docs: https://github.com/ilkerkarakaya/keepneuro
- Install & verification guide: https://github.com/ilkerkarakaya/keepneuro/blob/main/docs/INSTALL.md
- Adapter & plugin guide: https://github.com/ilkerkarakaya/keepneuro/blob/main/docs/ADAPTERS.md
- Security policy & vulnerability reporting: https://github.com/ilkerkarakaya/keepneuro/blob/main/SECURITY.md
