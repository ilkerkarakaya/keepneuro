# Grounded Document & Codebase Distillation (`kn ingest`)

KeepNeuro (`kn`) never makes hidden LLM API calls. Instead, `kn ingest` provides a deterministic, fail-closed **prepare → host agent → apply** protocol so your active coding assistant (Claude Code, Codex CLI, Antigravity, Cursor, VS Code, etc.) can distill existing documentation, specs, PDFs, DOCX files, or source folders into SHA-256-pinned `.brain/wiki/*.md` pages.

> **Do I need `kn ingest` for every existing repository?**
> No. Running `kn init` already indexes all supported source code, configs, Markdown, PDFs, and DOCX files locally into `index.sqlite3` (Layer 0) for instant `kn recall` and native hooks — and `kn init --bootstrap` mines up to 5 high-signal git revert/hotfix/breaking-change records with zero LLM calls. Use `kn ingest` (or `/kn ingest`) when you want distilled architectural summaries or curated `.brain/wiki/*.md` notes backed by verified source citations.

---

## Easiest Way: `/kn ingest` Inside Your AI Assistant

After running `kn install` once and `kn init` in your project, simply type inside Claude Code, Antigravity, Cursor, or Codex (`$kn ingest`):

```text
/kn ingest docs/
```

The lightweight `/kn` skill automatically checks for unignored archive/backup folders first, runs `kn ingest --prepare`, handles pagination (`--offset`), synthesizes grounded `.brain/wiki/*.md` notes with exact `sha256` evidence and `Related: [[...]]` Obsidian cross-links, applies them atomically with `kn ingest --apply`, extracts critical project-wide decisions/rules into `.brain/memory/` via `kn remember`, runs `kn check` to flag stale root `AGENTS.md`/`CLAUDE.md` drift, refreshes `.brain/_kn_map.md` if Obsidian is configured, removes temporary JSON files, and discloses any truncated or skipped inputs.

---

## CLI Reference

```sh
# 1. Print the exact --apply JSON contract and limits (works anywhere)
kn ingest --schema

# 2. Extract a bounded, sanitized JSON source package (defaults to '.' when no path is given)
kn ingest docs/ --prepare --max-tokens 12000 --max-files 64
kn ingest docs/ --prepare --max-tokens 12000 --max-files 64 --offset <next_offset>   # continue when next_offset is returned

# 3. Apply a verified single-item or batch JSON payload atomically into .brain/wiki/*.md
kn ingest --apply notes.json
```

### Limits & Security Guarantees

| Limit / Check | Enforced Rule |
| :--- | :--- |
| **Prepare token cap** | Default `4,000`, maximum `16,000` serialized JSON tokens per page (`--max-tokens`) |
| **Prepare file / walk caps** | Default `32`, max `128` files per batch page (`--max-files`), max `128` input paths, `64 MiB` raw bytes/page, `20,000` walked entries |
| **Apply payload cap** | `8 MiB` regular file (no symlinks), max `128` wiki items per batch, max `32` evidence entries per item |
| **Target confinement** | `target_rel_path` must stay strictly inside `.brain/wiki/*.md` (no symlinks, no ignored paths) |
| **Fail-closed grounding** | Every evidence entry is re-verified live via `os.OpenRoot` against canonical-LF `sha256`, 1-based line/paragraph/PDF-page bounds, and case/whitespace-normalized `excerpt` match |
| **Crash safety & sync** | Writes atomically behind `lifecycle.lock` (batch payloads also use an out-of-repo recovery journal `meta/<id>/ingest-tx.json`), then strictly syncs written paths into `index.sqlite3` |

*Note on single-file vs. batch flows:* Passing a single regular file without `--offset`/`--max-files` emits a compact single-file `IngestPackage` (truncating chunks to `--max-tokens` without pagination); passing directories, multiple paths, or paging flags uses the paginated `IngestBatchPackage`. If a single oversized file is partially extracted in batch mode, pagination still advances past it — always inspect per-source `"truncated": true` flags and top-level `"skipped"` counts rather than assuming exhaustive coverage. If `kn ingest --apply` reports files were written but incremental index sync failed, run `kn sync` instead of re-applying.

---

## Apply JSON Format (`schema_version: 2`)

Run `kn ingest --schema` at any time to print this contract directly from `kn`:

```json
{
  "schema_version": 2,
  "items": [
    {
      "schema_version": 2,
      "target_rel_path": ".brain/wiki/architecture.md",
      "title": "Broker TLS & Frame Limits",
      "kind": "wiki",
      "body": "The broker enforces TLS 1.3 and caps frame payloads at 4 MiB.",
      "evidence": [
        {
          "path": "config/broker.yaml",
          "line_start": 1,
          "line_end": 6,
          "sha256": "<64-hex source_sha from kn ingest --prepare>",
          "excerpt": "max_frame_bytes: 4194304"
        }
      ]
    }
  ]
}
```

- **Code / text / Markdown:** provide 1-based inclusive `line_start` and `line_end`.
- **PDF (`.pdf`):** provide 1-based `page > 0` (do not combine with `line_start`/`line_end`).
- **Word (`.docx`):** provide 1-based paragraph indices in `line_start` and `line_end`.
