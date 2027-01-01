# Getting Support for KeepNeuro

## Before Opening an Issue

1. Check the relevant documentation:
   - [README.md](README.md) — Quick Start, daily commands, and FAQ
   - [docs/INSTALL.md](docs/INSTALL.md) — Verified installers, checksum/OIDC verification, `.brain/config.yaml`, and environment overrides
   - [docs/ADAPTERS.md](docs/ADAPTERS.md) — Claude Code plugin/hooks, Codex CLI `/hooks`, Antigravity (`agy`), and IDE MCP configs
   - [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — Storage surfaces, verification rules, and `kn check`
2. Run local diagnostics inside your repository (nothing about your project is sent):
   ```sh
   kn version
   kn status
   kn doctor --json
   ```
3. If recall returns no output unexpectedly, inspect the abstention reason directly:
   ```sh
   kn recall "<your query>" --strict --json
   ```

> **Privacy note:** Before posting diagnostics, redact queries, source snippets, repository names, absolute paths, session identifiers, and any confidential project information.

## Where to Ask Questions & Report Bugs

- **Bugs and regressions:** Open a [Bug Report](https://github.com/ilkerkarakaya/keepneuro/issues/new?template=bug_report.yml) with `kn version`, OS/architecture, harness name/version, and minimal reproduction steps.
- **Feature requests and adapter ideas:** Open a [Feature Request](https://github.com/ilkerkarakaya/keepneuro/issues/new?template=feature_request.yml).
- **Security vulnerabilities:** Do **not** open a public issue. Follow [SECURITY.md](SECURITY.md) to report privately via GitHub Security Advisories.
