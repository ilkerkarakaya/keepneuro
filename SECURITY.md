# Security Policy

## Supported Versions

Only the latest minor release line receives full maintenance; the immediately preceding minor line receives critical security fixes only.

| Version | Supported |
| :--- | :---: |
| `2.8.x` | Yes |
| `2.7.x` | Security fixes only |
| `< 2.7` | No — upgrade to latest release |

## Reporting a Vulnerability

Please report security vulnerabilities privately through GitHub Security Advisories:
`https://github.com/ilkerkarakaya/keepneuro/security/advisories/new`

If Private Vulnerability Reporting is unavailable on your client, contact the `ilkerkarakaya` maintainer via GitHub rather than opening a public issue. Include the affected `kn version` output, OS/architecture, reproduction steps, and impact.

## Honest Security Model & Boundaries

KeepNeuro (`kn`) is a **single static Go binary** (`CGO_ENABLED=0`) that **never sends project data over the network** and has no required runtime daemon or interpreter. Optional Git-backed workflows (`kn init --local`, `kn init --bootstrap`, `kn check --staged`, and linked `git worktree` verification) invoke the local `git` CLI when present.

### What KeepNeuro Enforces
- **One narrow use of the network:** At most once a day a release build asks `https://github.com/ilkerkarakaya/keepneuro/releases/latest` for the newest version number. The background sync, `kn install`, `kn init` and `kn status` do this, hooks never do. The request carries the name `keepneuro` and nothing about the user, the computer or the project; GitHub sees the IP address, as for every web request. Only an answer of the form `v1.2.3` is accepted. `kn update` downloads a release only after a yes (or `--yes`), from the same place and with the same SHA-256 and version checks as the installer script, which is part of the program. `KEEPNEURO_NO_UPDATE_CHECK=1` turns all of this off, and builds from source never do it. A test checks that no other package of `kn` uses the network.
- **Everything else stays local:** All indexes (`index.sqlite3`), usage counters (`usage.sqlite3`), and pending automation queues (`pending-events.jsonl`) stay on the local filesystem. *(`kn benchmark --live` starts your own assistant, after asking you. Host coding agents apply their own model-provider data policies.)*
- **Zero raw prompt or snippet storage in telemetry:** `usage.sqlite3` stores only session token totals, abstention reason counters, and sanitized repo-relative delivery metadata (`record_id`, `path`, `line_start`, `line_end`) — never raw prompts, secrets, or snippet text. `pending-events.jsonl` holds at most 1,000 transient sanitized automation events (command, cwd, changed paths, truncated error summary, and single-sentence sanitized `RuleText` candidates when a user explicitly states a project-scoped rule — never full raw prompts or detected secrets) and is drained on `kn sync` and deleted by `kn deinit --apply`.
- **Explicit repository trust & hardened in-repo runtime:** By default, per-project runtime data (`index.sqlite3`, `usage.sqlite3`, `pending-events.jsonl`, `auto-journal.json`, and working locks) lives inside `.brain/.local/` (protected by `.brain/.local/.gitignore` containing `*` and hard-excluded from indexing) so deleting a project folder leaves zero per-project index bloat on the PC. Machine-local security state stays strictly out-of-repo in a single `<stateBase>/trusted.json` (`0600`) and lazy `meta/<project_id>/` (for `ownership.json` and pre-edit backups). Before calling `sql.Open` on any in-repo SQLite file, KeepNeuro enforces fail-closed pre-open checks: symlink-free path chain, live project-root OS directory identity (`dir_id`), exact OS file-identity binding on `index.sqlite3`/`usage.sqlite3` and their persisted `-wal`/`-shm` sidecars (Windows 128-bit `FileIdInfo` / Unix `dev:ino`), unconditional rejection of rollback `-journal` files, HMAC-SHA256 authentication on `pending-events.jsonl` and `auto-journal.json` (plus monotonic `journal_min_rev` anti-rollback enforcement on `auto-journal.json`), and automatic fallback to out-of-repo `external` mode on detected cloud-synced folders (Windows OneDrive/Cloud Files/Dropbox/iCloud/GDrive & UNC/DRIVE_REMOTE; macOS CloudStorage/Mobile Documents/Dropbox/OneDrive; Linux `/proc/self/mountinfo` NFS/CIFS/FUSE network/cloud mounts, GVFS, Dropbox, OneDrive). Hooks and MCP fail closed on untrusted or freshly cloned repositories until explicit `kn init` runs (which discards untrusted runtime files before creating fresh bound DBs), with the sole exception of bidirectionally verified linked `git worktree` checkouts inheriting trust tethered via `inherited_from` (revoked cleanly by `kn deinit --apply` or main-repo deinit).
- **Filesystem confinement:** Indexing, config loading (`.brain/config.yaml` via `os.OpenRoot` + `os.SameFile`), read-time SHA-256 freshness verification, manual `--evidence` hashing, and `kn init`/`kn deinit` reject symlinks and path traversals outside the canonical workspace root (`os.OpenRoot` + `SafeJoin`).
- **Default secret & exclusion hygiene:** Repo-local `.git/info/exclude` (excluding KeepNeuro's own balanced `--local` block), root and nested `.gitignore`, `.brain/.brain-ignore`, `.brain/config.yaml` `exclude`, and live `.env` / `.env.*` files (except `.env.example`, `.env.sample`, `.env.template`) are excluded by default and re-checked fail-closed at recall and `kn remember --evidence` time (malformed ignore globs fail closed rather than silently dropping rules). Global user `core.excludesFile` is intentionally not read to keep repository recall deterministic across developer machines.
- **Cross-OS evidence integrity & strict pin enforcement:** `evidence_hashes` pins canonical LF-normalized SHA-256 digests for text files (keeping known binary formats and NUL-containing files raw). In strict recall/hook mode, derived memory records declaring `evidence` paths must carry complete valid 64-hex `evidence_hashes` (`missing_evidence_hash` / `invalid_evidence_hash` fail-closed).
- **Release supply-chain hygiene:** Release workflows pin GitHub Actions to immutable commit SHAs, embed target-specific `THIRD_PARTY_NOTICES.txt` and per-component `licenses/` (with normalized LF line endings) in every archive, publish `SHA256SUMS.txt` and per-target deterministic CycloneDX 1.5 flat-inventory SBOMs (`kn_<version>_<os>_<arch>.cdx.json`) extracted from compiled binary `debug/buildinfo`, and attach GitHub OIDC build-provenance attestations.
- **Defense-in-depth text filtering:** Known credential patterns (AWS, GitHub, Anthropic, OpenAI, Google, Slack, Stripe, GitLab, JWT, PEM private keys, bearer/URL credentials) and common prompt-injection tags are redacted/blocked before indexing and delivery.

### Explicit Non-Goals (Honest Limitations)
- **Not a certified DLP:** Regex-based secret scanning is defense-in-depth and cannot guarantee detection of arbitrary proprietary secrets or custom token formats. Always keep sensitive files in `.gitignore`, `.git/info/exclude`, or `.brain/.brain-ignore`.
- **Not a model-level prompt-injection guarantee:** Content delivered via hooks or MCP enters the host AI agent's context window; KeepNeuro cannot guarantee how a host LLM treats untrusted text inside indexed repository files.
- **No OS code signing (Authenticode / Apple notarization):** Pre-built binaries are checksum-verified and SBOM/provenance-attested, but not signed with paid Authenticode or Apple Developer ID certificates; strict EDR/AppLocker/Gatekeeper policies should allowlist by SHA-256 or build from source.
- **No RBAC / centralized audit shipping:** Access control follows standard OS and Git repository permissions.
