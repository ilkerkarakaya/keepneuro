# AGENTS.md — KeepNeuro

KeepNeuro (`kn`) is a single static Go binary (`CGO_ENABLED=0`) providing verified local project recall, autonomous memory lifecycle management, and deterministic consistency checking across AI coding harnesses (Claude Code, Codex CLI, Antigravity, and MCP-compatible IDEs).

## Product Philosophy (Non-Negotiable — see `docs/VISION.md`)

- **Basic Tool Simplicity & Easy Plugin Setup:** Zero external dependencies, 1-step binary + effortless harness/plugin installation, minimal daily CLI (`init`, `recall`, `remember`, `check`, `status`), and silent autonomous operation without bothering the user.
- **Minimal / Single-Folder Repo Footprint:** Per-project working SQLite/queues/locks live inside `.brain/.local/` (auto-ignored by `.brain/.local/.gitignore`, hard-excluded from indexing, and guarded pre-`sql.Open` by machine-local OS file-identity + HMAC bindings in `<stateBase>/trusted.json`), so deleting a project folder leaves zero per-project index bloat on the PC; security trust, `hook_sources`, and lazy pre-edit backups (`meta/<id>/`) ALWAYS stay out-of-repo, with automatic fallback to out-of-repo `external` mode on cloud-synced folders, network mounts, or explicit `KEEPNEURO_STATE_DIR`. `kn init` writes only what the detected/selected harness needs (and `--local` hides untracked KeepNeuro paths via `.git/info/exclude`, while already-tracked files remain visible per Git semantics), targeting a single `.brain/` directory wherever global hooks or native plugins are supported.
- **First-Lookup Verified Truth & Net-Token-Positive:** Deliver the fastest (`<= 75 ms` cold p95), freshest, line-numbered evidence to every LLM/agent as projects evolve — with zero startup dumps, zero hidden LLM calls, zero local embedding/daemon bloat, and zero false injections on unrelated turns.
- **Zero-Makeup Honesty:** Never overfit benchmarks, never hide warmup costs or unmeasured surfaces, and enforce fail-closed privacy/freshness everywhere.

## Repository Layout

- `cmd/kn/` — CLI entry point (`init`, `install`, `update`, `sync`, `recall`, `map`, `remember`, `supersede`, `check`, `status`, `doctor`, `ingest`, `hook`, `mcp`, `benchmark`, `deinit`, `version`)
- `internal/adapter/` — harness hooks (`claude`, `codex`, `antigravity`), MCP server, portable `init`/`deinit`
- `internal/benchmark/` — `kn benchmark`: questions from the index, search test, optional live comparison with the user's assistant
- `internal/consistency/` — deterministic `kn check` rules, ingest runs (preview, limit, continuation, coverage), selection of values and limits, and page writing
- `internal/projectmap/` — `kn map`, `kn ingest` and the Obsidian cards: links between documents, notes, shared names and code, with their values and limits
- `internal/extract/` — polyglot code, Markdown, YAML/JSON/TOML, DOCX, and pure-Go PDF extractors
- `internal/index/` — SQLite FTS5 (BM25F contentless index), B-tree anchors, incremental & parallel chunked sync
- `internal/memory/` — `.brain/memory/` Markdown record writer, supersede, crash-safe autonomous journal
- `internal/release/` — finds and installs newer releases; the only package with network access
- `internal/retrieval/` — strict abstention, read-time SHA-256 freshness + active ignore verification, line-numbered fair-share packing
- `internal/schema/` — single version constant (`AppVersion`), config defaults (`320` turn / `900` session), wire types
- `internal/security/` — path traversal / symlink guards (`SafeJoin`), secret & prompt-injection sanitizer
- `internal/telemetry/` — zero-content `usage.sqlite3`, abstention reason counters, `kn doctor`
- `internal/workspace/` — canonical root resolution, trust & ownership ledgers, nested `.gitignore` matcher
- `editors/vscode/` — VS Code extension in plain JavaScript without dependencies; it runs the installed `kn`
- `tests/tier1/` — 9 deterministic compiled-binary release-gate tests (27 init/retrieval checks including 19 direct positive recall cases, 300 negative prompts + 15 compiled-hook checks, token budget/dedup, staleness/ignore, `kn check` precision, privacy/security, fresh-process hook latency in both `external` and real `project` `.brain/.local/` modes, and 2,000-file scale)
- `tests/upgrade/` — release gate that builds every release tag, sets up projects with it and upgrades them to the current source
- `tests/canary/` — opt-in live harness visibility tests (`KEEPNEURO_RUN_CANARY=1`)

## Invariants

- Keep `CGO_ENABLED=0` static builds green on Linux, macOS, and Windows.
- Only `internal/release` may use the network: it asks GitHub for the newest version number about once a day, after a failure again after an hour (never from a hook, off with `KEEPNEURO_NO_UPDATE_CHECK=1`) and installs a release after the user says yes. `scripts/network_test.go` guards this. Requests carry no data about the user or project.
- Never store raw prompts/snippets in telemetry DBs.
- Run `CGO_ENABLED=0 go vet ./...`, `CGO_ENABLED=0 go test -count=1 ./cmd/... ./internal/... ./scripts/...`, `CGO_ENABLED=0 go test -count=1 ./tests/upgrade/...` (needs the release tags), and `CGO_ENABLED=0 go test -count=1 -p 1 -v ./tests/tier1/...` before finalizing any change.
