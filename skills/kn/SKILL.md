---
name: kn
description: Run KeepNeuro verified project memory commands (/kn init, /kn ignore, /kn ingest, /kn recall, /kn remember, /kn check, /kn obsidian, /kn status, /kn update).
disable-model-invocation: true
---
<!-- keepneuro-managed-skill -->

# KeepNeuro (`/kn`)

Route the user's `/kn` (or `$kn`) invocation to the matching local `kn` CLI workflow. KeepNeuro makes zero outbound calls; never paste secrets into memory records.

## Subcommands

Parse the first token after `/kn`:

| Invocation | Action |
| :--- | :--- |
| `/kn` *(no args)* | Display this concise command table (`init`, `ignore`, `ingest`, `recall`, `remember`, `check`, `obsidian`, `status`, `update`) and stop. |
| `/kn init [flags]` | Run `kn init` (pass through flags such as `--local`, `--global-hooks`, `--bootstrap`, `--ide <name>`), then run `kn status --json` to confirm `"healthy": true` and `"trusted": true`. If archive folders are detected, offer `kn ignore --archives`. |
| `/kn ignore [paths...]` | Run `kn ignore --archives` (or `kn ignore <paths...>`) to exclude noisy archive/backup folders in `.brain/.brain-ignore` and immediately re-sync. |
| `/kn ingest [paths...]` | Run the grounded distillation workflow below to distill existing docs, specs, PDFs, DOCX, or code folders into SHA-256-pinned `.brain/wiki/*.md` pages and durable `.brain/memory/` records. |
| `/kn recall <query>` | The index matches words. Start with a symbol, filename, or terms in the code's language. Run `kn recall "<query>" --strict` and cite the returned `path:Lstart-Lend` lines. If strict mode abstains, retry once with `kn recall "<query>" --json`, switching to the other language when the question and code use different languages. Check each `verified` flag and disclose any unverified results. |
| `/kn remember <text>` | Run `kn remember "<text>"` with `--kind decision\|solved\|rule` and `--evidence <paths>` whenever source files back the claim. |
| `/kn check [flags]` | Run `kn check` (supports `--staged`, `--changed`, `--strict`) and report findings with both cited file ranges, highlighting root instruction drift (`AGENTS.md`, `CLAUDE.md`) and any archive-folder noise tips. |
| `/kn obsidian [flags]` | Run `kn obsidian` (supports `--dry-run`, `--force`, `--json`) to configure `.brain/.obsidian/` graph colors/plugins and refresh the `.brain/_kn_map.md` vault hub, then tell the user to open `<project>/.brain/` as an Obsidian vault. |
| `/kn status` | Run `kn status` (shows active `kn` version, binary path, mode, connected hooks, indexed counts, and memory records) and `kn install --status` when checking global assistant integrations. |
| `/kn update` | Upgrade the single global `kn` binary via the verified workflow below (`brew upgrade keepneuro`, `scoop update keepneuro`, or SHA-256/OIDC-verified installer), then run `kn update` to move all hooks, skills and projects to it. |

## Grounded Distillation Workflow (`/kn ingest [paths...]`)

Use this when distilling an existing repository, documentation tree, PDF, or DOCX into `.brain/wiki/*.md` and `.brain/memory/`:

1. **Verify initialization & check archive noise first:** Run `kn status --json`. If the repository is not initialized yet, run `kn init` first. Inspect top-level folders for obvious archive, backup, or old-version directories (e.g. `archive/`, `old/`, `99_*_Arsiv/`). If unignored archive folders exist, offer to run `kn ignore --archives` (or `kn ignore <dir>`) before `--prepare` (never exclude user folders without consent), and pass active live paths to `--prepare`.
2. **Check compatibility before writing.** Run `kn ingest --schema`. Require `"apply_schema_version": 3`. If missing or different, stop and report the installed binary version. Never fall back to v2. The separate `schema_version` in this command's output describes the general format. Limit each payload to 128 items, 32 evidence entries per item and 8 MiB.
3. **Prepare bounded source packages:** Run:
   ```sh
   kn ingest <paths...> --prepare --max-tokens 12000 --max-files 64
   ```
   *(Omit `<paths...>` to default to `.`, or target specific high-value folders like `docs/` or `specs/` to avoid scanning noise.)*
4. **Check every page.** Follow each `next_offset` with `--offset N`. Check single-file and per-source `truncated` even when the outer value is false. Report partial coverage, including PDF and DOCX, and skipped counts without naming filtered paths or adding repeated scan totals. Never bypass filters by reading raw files to fill gaps.
5. **Draft the batch.** Use a private temporary JSON file outside the project. Set `"schema_version": 3` at the root. Each item in `items` inherits that version. Include these fields in each item.
   - `"target_rel_path": ".brain/wiki/<name>.md"`
   - `"title"`, `"kind"` (e.g. `"wiki"`), and `"body"` — place key numbers, rules, and decisions in concise bullet lines (`<= 120` chars per bullet) directly under each section heading so tight `320`-token hook turns surface exact facts immediately. When distilling 2+ related wiki pages, end each page with a concise `Related: [[wiki/<other-a>]] [[wiki/<other-b>]]` footer so Obsidian Graph View connects topics cleanly.
   - `"evidence"`: one or more grounded objects with exact `"path"`, `"sha256"` (from `source_sha`), verbatim `"excerpt"` present in that span, and either `"line_start"`/`"line_end"` (1-based lines for code/text, or 1-based paragraph range for `.docx`) or `"page"` (1-based page number for `.pdf`).
6. **Apply atomically & populate `.brain/memory/`:**
   - Check each claim against the permitted source text. A matching hash and excerpt establish the citation. They cannot establish that a summary is correct. Stop if sources disagree.
   - Run `kn ingest --apply <tmp-json-path>` and remove the temporary file even on failure. On `target_conflict`, stop all writes and ask the user to compare the affected pages. Never retry automatically with `--replace`. If indexing failed after publication, run `kn sync`.
   - Only after success and user approval, use `kn remember --kind decision|rule|solved --evidence <paths>` for decisions, rules or solutions directly supported by the original evidence. Never promote a summary alone or copy secrets.
7. **Check root drift & verify auto-refreshed Obsidian vault:**
   - Run `kn check` and explicitly flag any version/number contradictions between root instruction files (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`) and the freshly distilled `.brain/wiki/` pages (propose edits; do not overwrite root files without user approval).
   - Verify `.brain/.obsidian/` and `.brain/_kn_map.md` (auto-refreshed by `init`, `ignore`, `ingest --apply`, and `remember`; run `kn obsidian --force` only if custom refresh is needed).
   - Run `kn status` and summarize created `.brain/wiki/*.md` pages, saved `.brain/memory/` records, root drift alerts, and any truncated/skipped files.

## Verified Upgrade Workflow (`/kn update`)

KeepNeuro's `kn` binary makes zero outbound network calls; upgrades run via your package manager or the official checksum-verified installer:

1. **Inspect current installation:** Run `kn version` and `kn install --status`.
2. **Upgrade the global binary:**
   - **Homebrew (macOS/Linux):** If `kn` is managed by Homebrew, run `brew upgrade keepneuro`.
   - **Scoop (Windows):** If `kn` is managed by Scoop, run `scoop update keepneuro`.
   - **Official installer (default):** Download `scripts/install.ps1` (Windows) or `scripts/install.sh` (macOS/Linux) from `https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/main/scripts/` into a fresh temp directory, run it (enforces `SHA256SUMS.txt` and atomic rollback; also verify the release archive with `gh attestation verify` when `gh` is available), and remove the temp directory.
3. **Move everything to the new binary:** Run `kn update`. It updates global hooks, `/kn` skills, and the hooks and MCP entries of every registered project. It keeps notes, settings, usage data and hand edits. Report each `attention:` line with its command. If it mentions Codex, tell the user to approve the hooks once via `/hooks`.
4. **Verify:** Run `kn version`, `kn install --status` and `kn status`. No `problem:` line and `healthy=true` mean that nothing uses an older version.

If a KeepNeuro setup notice says that settings still use an older version, ask the user a yes/no question first. On yes, run step 3 and 4. On no, give the user the command and do not ask again in this session. If a sandbox blocks `kn update`, ask the user to approve it or to run it in a terminal. Never edit the hook files by hand.
