# KeepNeuro Architecture

KeepNeuro combines **project-local zero-bloat storage (`.brain/` + gitignored `.brain/.local/`)** with a **tiny machine-local security anchor (`trusted.json` + lazy `meta/<project_id>/`)**, separating zero-LLM deterministic indexing/memory/consistency from opt-in host-agent deep workflows.

```text
+----------------------------------------------------+      +---------------------------------------------+
| In-Repo Surface: .brain/                           |      | Machine-Local Security Anchor (OS App-Data) |
|  Portable (Git-safe Markdown/YAML):                |      |  - trusted.json (0600, ~2 KB total):        |
|   - config.yaml, .brain-ignore                     |      |    dir_id, DB/WAL/SHM FileIDs, hmac_key,    |
|   - memory/{decisions,solved,rules.md}, wiki/*.md  |<---->|    journal_min_rev, hook_sources            |
|  Local runtime (.brain/.local/, .gitignore = "*"): |      |  - locks/lifecycle-<id>.lock                |
|   - index.sqlite3* (WAL + FTS5 + PERSIST_WAL)      |      |  - meta/<id>/ (lazy: ownership, backups)    |
|   - usage.sqlite3*, HMAC pending-events & journal  |      |  - projects/<id>/ (auto-fallback on cloud   |
|  (Delete project folder => 0 MB index bloat on PC) |      |    sync / UNC or KEEPNEURO_STATE_DIR)       |
+----------------------------------------------------+      +---------------------------------------------+
                         ^                                                        ^
                         |                                                        |
         Layer 1 (0-LLM, 6 locks) & Layer 2 (--prepare/--apply)     Layer 0 (0-token extractors)
                                                                    & Hooks (250ms watchdog, RO)
```

## Hardened Hybrid Storage Design (`v2.6.0+`)

### 1. Project Surface: `.brain/` (Portable Markdown + Gitignored `.brain/.local/` Runtime)

Everything belonging to a project lives under a single **`.brain/`** folder:

```text
.brain/
  config.yaml                 # Runtime budgets, autonomy mode, state_mode, strict_floor, exclude (max 64 KiB)
  .brain-ignore               # Path ignore rules layered alongside root & nested .gitignore
  memory/
    decisions/*.md            # Architecture & product decisions (YAML frontmatter)
    solved/*.md               # Verified bug fixes with fix_ref & error_signatures
    rules.md                  # Append-only <!-- kn-rule:start {...} --> project rules
  wiki/*.md                   # Grounded Layer 2 distilled notes (with evidence refs)
  .local/                     # Project-local runtime state (default mode; hard-excluded from indexing)
    .gitignore                # Contains "*" so Git, rg, fd, and IDEs ignore runtime binaries automatically
    index.sqlite3{,-wal,-shm} # Pure-Go SQLite WAL + contentless multi-column BM25F FTS5 index (schema v2.5)
    usage.sqlite3{,-wal,-shm} # Session budgets, dedup, zero-content abstain counters (90d prune)
    pending-events.jsonl      # HMAC-SHA256 authenticated bounded queue (max 1,000 sanitized EventV2 lines)
    auto-journal.json         # HMAC-SHA256 + monotonic revision anti-rollback Layer 1 write journal
```

Deleting the project folder removes its entire SQLite index, telemetry DB, and pending queue automatically (**`0 MB` orphaned index bloat** on the PC). Copying a project folder to another machine preserves `.brain/memory/` and `.brain/wiki/` cleanly; running `kn init` on the new machine discards the untrusted `.brain/.local/` binaries before creating fresh OS-bound databases.

### 2. Machine-Local Security Anchor: OS Local App-Data (`<stateBase>`)

Each project resolves to a canonical root (symlink & Windows NTFS junction evaluated, Windows 8.3-expanded, macOS NFD/case-folded while preserving Turkish `U+0130`) and hashes to a 16-character hex `<project_id>`. The machine-local base directory lives at:

- **Windows:** `%LOCALAPPDATA%\keepneuro\`
- **macOS:** `~/Library/Application Support/keepneuro/`
- **Linux:** `${XDG_DATA_HOME:-~/.local/share}/keepneuro/`

Inside `<stateBase>`, KeepNeuro keeps ONLY security-critical state that **must never** be controlled by a cloned repository:

| Path | Purpose |
| :--- | :--- |
| `trusted.json` (`0600`) | Single machine-local trust registry binding `project_root`, live OS `dir_id`, `state_mode`, `brain_dir`, exact OS file identities (`db_file_id`, `db_wal_file_id`, `db_shm_file_id`, `usage_file_id`, `usage_wal_file_id`, `usage_shm_file_id`), 32-byte `hmac_key`, monotonic `journal_min_rev`, `hook_sources`, and linked worktree `inherited_from` / `revoked` flags. Stale entries for deleted projects are pruned silently after 7 days & 2 missing observations (skipping disconnected drives/volumes). |
| `locks/lifecycle-<id>.lock` | Out-of-repo project lifecycle lock (`kn init` / `kn deinit` / worktree bootstrap) and shared `git-exclude-<hash>.lock`. |
| `meta/<project_id>/` *(lazy)* | Created only when needed for `ownership.json`, `init-backups/`, `ingest-tx.json`, `ingest-backups/`, `ingest-run.json`, or `migrate-backups/`. Never placed inside the repo; omitted entirely when global hooks or the Claude plugin keep only `.brain/`. |
| `projects/<project_id>/` *(auto-fallback)* | Used automatically when the project sits inside a detected cloud-synced folder or network mount (Windows: UNC/`DRIVE_REMOTE`/OneDrive/Cloud Files/Dropbox/iCloud/GDrive; macOS: `Library/CloudStorage`/`Mobile Documents`/Dropbox/OneDrive; Linux: `/proc/self/mountinfo` NFS/CIFS/FUSE network & cloud mounts, `/gvfs/`, `/net/`, Dropbox, OneDrive), when `.brain/config.yaml` sets `state_mode: external`, or when `KEEPNEURO_STATE_DIR` is set (benchmark/CI/sandbox isolation; fails closed if resolved inside the project root). |

### Pre-`sql.Open` Security Gates (In-Repo Project Mode)

Before calling `sql.Open` on any file in `.brain/.local/`, KeepNeuro enforces fail-closed OS verification:

1. **Symlink-free chain:** Verifies `<root> -> .brain -> .local` and all DB/sidecar files via `os.OpenRoot` / `Lstat` / Windows `FILE_FLAG_OPEN_REPARSE_POINT`.
2. **Rollback `-journal` unconditional reject:** Any `*-journal` file next to an in-repo WAL DB is rejected before `sql.Open`.
3. **OS file-identity binding:** Verifies `dir_id` (project root) and exact OS `FileIdentity` (`win128` `FileIdInfo` on Windows NTFS/ReFS; `unix:dev:ino` via pure `Lstat` on Linux/macOS without disrupting POSIX advisory locks) for `index.sqlite3`, `usage.sqlite3`, and their persisted `-wal` / `-shm` sidecars (`SQLITE_FCNTL_PERSIST_WAL` + verified `busy==0` `PRAGMA wal_checkpoint(TRUNCATE)` on write close).
4. **HMAC-SHA256 + Anti-Rollback:** Both `pending-events.jsonl` and `auto-journal.json` require valid HMAC-SHA256 signatures keyed by machine-local `trusted.json.hmac_key`; `auto-journal.json` additionally enforces monotonic `revision >= trusted.json.journal_min_rev` (snapshotting existing bytes fail-closed before writing and restoring them if `trusted.json` advancement fails).
5. **Legacy `v2.5.0` migration (`kn init` only):** Pre-`v2.6.0` out-of-repo projects continue working in `external` mode during hooks and `kn sync` with zero silent migration; running `kn init` coordinates legacy operation locks (`queue-process`, `memory-auto`, `pending-events`, `sync`, `usage-recover`) plus a `BEGIN EXCLUSIVE` transaction on legacy `usage.sqlite3` (copying all telemetry tables and fencing lingering handles with `RAISE(ABORT)` triggers before cleanup), re-signs `auto-journal.json` & `pending-events.jsonl`, SHA-256-verifies copied `ownership.json`/backups in `meta/<id>/` (failing closed on conflicts and re-verifying SHA-256 right before removing any legacy copy while preserving forensic `.corrupt-*` files), commits `trusted.json`, disarms legacy `trust.json`, and removes verified legacy artifacts.

## Three-Tier Update Hierarchy

### Layer 0 — Deterministic Extractors (0 LLM Tokens)

Triggered by `kn init`, `kn sync`, or detached background `kn sync --bg` on session stop. Every extractor enforces regular-file checks, size caps (`16 MiB` text / bounded decompressed binary limits), root & nested `.gitignore` + `.brain/.brain-ignore` + default exclusions (lockfiles, minified bundles, live `.env*` while keeping `.env.example`/`.env.sample`/`.env.template`), and secret redaction (`[REDACTED]`) before indexing:

- **Markdown** (`.md`, `.markdown`, `.mdx`): YAML frontmatter, heading-path chunking, Markdown table claim extraction.
- **Code**: Go AST (`.go`) plus deterministic extractors for TypeScript/JavaScript, Python, PowerShell, Rust (`.rs`), Java (`.java`), Kotlin (`.kt`/`.kts`), C# (`.cs`), C/C++ (`.c`/`.cc`/`.cpp`/`.h`/`.hpp`), SQL (`.sql`), Shell (`.sh`/`.bash`/`.zsh`), Terraform (`.tf`; `.tfvars` is excluded by default as secret-bearing), `Dockerfile`, and `Makefile`.
- **Parallel Chunked Sync**: Uses a bounded worker pool (`2..8` workers) and 250-file `BEGIN IMMEDIATE` chunks to bound peak memory and avoid starving concurrent hook readers; `Stop`-hook background sync walks the tree once and skips unchanged files by size and modification time, so shell-made changes and lost hook events are still found.
- **Structured Config**: `.yaml`, `.yml`, `.json`, `.toml`, `.env.example` / `.env.sample` / `.env.template` (structured claims and env definitions).
- **Binary Documents (Pure Go)**: `.docx` and `.pdf` (per-page extraction stored in `extract_pages` with per-page statuses). PDF text is placed by glyph position, so table rows stay together. A glyph without a reliable character becomes `U+FFFD`, and a page is searchable while at least three quarters of its glyphs can be read.
- **Plain Text**: `.txt`, `.rst`, `.adoc`.

### Layer 1 — Autonomous Memory (0 LLM Tokens, 6 Security Locks)

`kn sync` drains `pending-events.jsonl` and runs `memory.ProcessSessionEvents` under `memory-auto.lock` through 6 deterministic locks before writing any auto-memory:

1. **Verified `fail -> edit -> pass` chain:** A `solved` record requires matching `(session, command, cwd)` failure (supporting specific `TestName` failures resolved by a subsequent full suite pass on the same command+cwd), at least one non-brain source edit in between, and an `exit_code == 0` pass (`skipped`/`cancelled` rejected; unmatched open failures remain queued across syncs). Captured records are automatically enriched with changed symbol names from edited files and live `evidence_hashes`.
2. **Grounded decisions:** Automatically captures non-brain, symlink-free ADR Markdown files carrying either YAML frontmatter `status: accepted` or MADR/Nygard `Status: Accepted` headers under ADR paths (`docs/adr/`, `decisions/`, `adr-*.md`), pinned with `evidence_hashes`. Explicit manual decisions are saved via `kn remember` / `kn_remember` (or programmatic `decision_confirmed` events with `message_role: user` and a non-brain source diff).
3. **Explicit project-scoped user rules:** A `rule` record requires `message_role: user` and a line that starts with `Rule:` or `Kural:` followed by one durable instruction, after stripping code fences, blockquotes, and quoted strings. Rules are evaluated in memory during hooks so raw user prompts are never persisted to `pending-events.jsonl`.
4. **Idempotency deduplication:** Deterministic SHA-256 idempotency keys prevent duplicate writes across `auto-journal.json` and existing `.brain/memory/` records.
5. **Session write cap:** Enforces `autonomy == auto` and `max_auto_per_session` (default `3`, `0` disables auto writes, max `10`).
6. **Fail-closed sanitization + atomic undo journal:** Every candidate passes the shared security filter and atomically records its written SHA-256 (plus pre-supersede snapshots of any retired prior auto ADR) in `auto-journal.json` (rolling back written files if journal persistence or supersede fails), allowing `kn status --undo-last` to atomically revert unmodified auto-memories and restore superseded prior ADRs while refusing user-edited files.

### Layer 2 — Strictly LLM-Free Prepare / Apply Protocol

KeepNeuro itself never calls an external LLM API. Deep distillation and semantic contradiction checks split into two deterministic steps driven by the host agent:

- **Deep ingest (`kn ingest --deep` -> `--start` -> `--next` -> `--apply`):** The preview reads the documents locally and reports counts and tokens. Approval stores a plan in `ingest-run.json` in the machine-local metadata folder: the files with their hashes, the way of reading with its subjects, the assistant, the limit, the position and the tokens handed out so far. The plan id covers all of these, so a changed plan needs a new approval, and an empty plan cannot be approved. It holds no source text. Every package is built from the live files, so a changed source stops the run. `--apply` reads at most `8 MiB`, checks path, hash, line or page and excerpt of every evidence entry, compares the measurements of the page with the excerpts (`internal/extract/claims.go`), writes only below `.brain/wiki/`, and uses a recovery journal (`ingest-tx.json`). `--prepare` still returns one bounded JSON package. See [docs/INGEST.md](INGEST.md).
- **Map (`kn ingest`, `kn map`, `kn obsidian`):** `internal/projectmap` updates the index, then connects documents, notes, shared names and code from the index and the live files, and adds quoted lines with values and limits. A citation counts as current only while its quote is in the live source. Ignored and unreadable files are left out at read time. Go names are resolved with the standard library type checker, with empty packages in place of external imports. Nothing is downloaded or executed. The cards in `.brain/_kn_map/` end with a checksum and are replaced only while it fits. They are excluded from the index and from ingest.
- **Deep check (`kn check --deep --prepare` -> `kn check --deep --apply <file>`):** Packages up to 3 candidate file pairs (`<= 1500` tokens), supporting `--staged` snapshots. `--apply` reads bounded payloads (`8 MiB`) and validates both `evidence_a` and `evidence_b` ranges/excerpts against live files before emitting findings.

## Delivery, Retrieval & Security Model

- **Bilingual TR/EN Normalization & BM25F:** Splits camelCase, separators, and digit-letter boundaries; applies Turkish-safe ASCII folding (`İ/ı/ğ/ü/ş/ö/ç`), language-aware Turkish nominal suffix stripping (preserving English technical nouns), consonant softening/hardening query expansion (`p/b`, `k/g`), contentless 4-column BM25F weighting (`id_tokens`, `path_tokens`, `heading_tokens`, `body_tokens`), B-tree `file_anchors` + `symbols(name COLLATE NOCASE)` O(log N) anchor lookups, and DB-verified `recordScoped` isolation.
- **Strict Zero-Token Abstention & Repeat-Turn Compression:** `retrieval.HasStrictSignal` runs a zero-I/O pre-filter that skips SQLite completely on chitchat or mechanical edit prompts. Strict recall enforces `strict_floor` (default `0.25`), uses `CompactEnvelopeHeader` on turns 2..N of the same session, prunes weak trailing noise hits, and packs within per-turn (`320`) and per-session (`900`) caps.
- **Read-Time Freshness, Complete Evidence Pins, Atomic `rules.md` & Live Fallback (`os.OpenRoot`):** Every recalled hit is re-verified against live ignore rules (`.gitignore`, ancestor `.gitignore`, `.git/info/exclude`, `.brain/config.yaml`, `.brain/.brain-ignore`) and against the live file via `os.OpenRoot` + SHA-256 comparison (up to the `64 MiB` that the index accepts; a strict search reads at most `32 MiB` of files above `4 MiB`, so that a hook answers in time, and reports `verify_size_limit` beyond that). In strict mode, derived memory records declaring `evidence` paths MUST carry complete, valid 64-hex `evidence_hashes` (`missing_evidence_hash` / `invalid_evidence_hash` fail-closed) and every cited source file must match its live SHA-256 (`stale_evidence` on drift); open CLI search marks legacy unhashed records `Verified=false`. `.brain/memory/rules.md` is extracted atomically per `<!-- kn-rule:start/end -->` block with exact body line numbers rather than fixed 900-byte chunking. When a non-derived source file (`<= 256 KiB`, non-binary, non-ignored) was edited mid-session before `Stop` synced it, KeepNeuro performs a bounded read-only in-memory re-extraction (`<= 2` files per query) to serve live SHA-verified content instead of stale passages.
- **250 ms Internal Hook Deadline (Fail-Open):** `adapter.HandleHook` wraps every hook in a `250 ms` internal deadline (with up to `5 ms` post-commit stdout flush grace and worker-isolated output buffering), opens `index.sqlite3` strictly read-only (`OpenReadOnly`), and fails open on timeout, busy lock, untrusted repo, or `off: true`. Starting the detached background sync does not use up this deadline. The hook process stays alive for up to 2 s until that process has been created, because Windows can scan a program for longer than 250 ms before it starts.
- **Shared Fail-Closed Firewall (`internal/security`):** Inspects raw, control-character-stripped, and zero-width-stripped views to block cloud/API keys (`AKIA`/`ASIA`, `ghp_`/`github_pat_`, `glpat-`, `sk-ant-`, `sk-or-v1-`, `sk-`, Stripe `sk_live_`/`rk_live_`/`whsec_`, `AIza`, `xox*`, JWTs, Azure `AccountKey`/`SharedAccessKey`), PEM private keys, bearer tokens, URL credentials, generic secret assignments, and EN/TR prompt-injection phrases or role-delimiter tags across extraction, memory writes, event queuing, retrieval, and Layer 2 `--apply`.

## Third Pillar: Deterministic Consistency (`kn check`)

`kn check` executes 5 read-only, 0-token rules against `index.sqlite3` and live workspace files via `os.OpenRoot`. Every finding carries dual `path:line` references (`evidence_a` and `evidence_b`) and supports `--changed` scoping:

| Rule | What It Verifies |
| :--- | :--- |
| `numeric_unit` | Normalizes numeric values and units across structured configs, Markdown tables, and code claims within the same scope and monorepo service root (`services/*`, `apps/*`, `packages/*`, `cmd/*`, `modules/*`, `crates/*`, `libs/*`, plus shared root docs) and flags conflicting values (e.g., `30s` vs `5000ms`). Rows without a scope that differ within one table, or between tables in sibling folders, are `warning`s because they often describe different variants. A scope that only comes from the folder name counts as no scope here. `--strict` exits non-zero only on `error`-severity findings. |
| `symbol_ref` | Validates backticked project file paths, qualified `pkg.Symbol` identifiers, and frontmatter `fix_ref` entries in active `.brain/memory/` and `.brain/wiki/` docs against indexed files and symbols. |
| `config_env` | Compares environment variables read in non-test code against keys defined in structured configs / `.env.example` templates (ignoring ambient OS/CI vars), flagging close typos as errors and missing definitions as warnings. |
| `anchor_drift` | Verifies `[verified:path:Lstart-Lend]` (and optional `=expected` text or preceding inline-code tokens) in active Markdown files against live target lines. |
| `lifecycle` | Detects duplicate active record `id` values within the same scope, dangling `superseded_by` references, and cyclic `superseded_by` chains across `.brain/memory/` frontmatter and `kn-rule` blocks. |
