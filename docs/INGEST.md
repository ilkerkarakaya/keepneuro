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

The `/kn` skill checks compatibility and archive folders, prepares bounded pages, then drafts wiki notes with citations and Obsidian links. It reports skipped or partial inputs and stops on conflicts. A permanent decision or rule requires your approval and direct support from the sources.

The CLI verifies source hashes, locations and excerpts. A real citation can still accompany a mistaken conclusion. Text recall marks wiki content with `summary`. For structured results, check the path under `.brain/wiki/` or the legacy `brain/wiki/`. Always consult the original passage before acting on a consequential claim.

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
| **Crash safety & sync** | Both forms use the lifecycle and ingest locks, an out-of-repo recovery journal, per-file atomic writes and strict post-write index verification. |

*Note on single-file vs. batch flows:* Passing a single regular file without `--offset`/`--max-files` emits a compact single-file `IngestPackage` (truncating chunks to `--max-tokens` without pagination); passing directories, multiple paths, or paging flags uses the paginated `IngestBatchPackage`. If a single oversized file is partially extracted in batch mode, pagination still advances past it — always inspect per-source `"truncated": true` flags and top-level `"skipped"` counts rather than assuming exhaustive coverage. If `kn ingest --apply` reports files were written but incremental index sync failed, run `kn sync` instead of re-applying.

---

The single-file response always includes `truncated`. In a batch the final page can have `truncated: false` while a source on that page has `truncated: true`. Follow all offsets, check each source, and report gaps. Repeated scans may report the same skipped files. Do not sum repeated counters or disclose filtered paths.

## Protecting existing pages

New pages include `generated_sha256`. KeepNeuro checks the complete page, including comments, metadata and body, after normalizing CRLF to LF and excluding its own checksum line. This detects edits. It cannot authenticate authorship. Identical pages are left in place, and an unchanged generated page can be updated automatically.

If a different page has manual edits or no checksum, the entire batch stops with `target_conflict` and exit code 1. Compare the current page with the proposed content. Preserve any edits you still need. Only after reviewing one existing target, explicitly authorize its replacement.

```sh
kn ingest --apply notes.json --replace .brain/wiki/architecture.md
```

The path must match one target in the payload. The option cannot be repeated. Invalid metadata, unresolved merge conflicts, unsafe paths and invalid evidence still block publication. Never let an agent retry a conflict automatically.

The previous bytes of each changed page are retained outside the repository in the machine-local metadata directory. Project mode uses `meta/<id>`, external mode uses `projects/<id>`. The file is `wiki-previous/<hash>.bak`, where the hash is the SHA-256 of the UTF-8 project-relative target path with forward slashes. If a batch fails and you edited one of its pages in the meantime, your edit stays and the page from before the batch is kept here. A later successful change replaces that one backup. To recover, copy it to a scratch directory, compare it with the current page, restore the desired content and run `kn sync`. Review the backup count in `kn deinit` before `--apply` removes those backups.

Keep the metadata directory intact after an interruption. A subsequent apply reconciles an unfinished transaction before doing new work. If the CLI reports committed pages with pending backup finalization or an index error, fix the reported storage problem and run `kn sync`.

## Apply JSON format (v3)

Check for `"apply_schema_version": 3` in `kn ingest --schema`. The general schema and recovery journal remain at v2. Use version 3 on a single item or at the root of a batch. Nested items inherit that version and may repeat the same number. Older v2 payloads still receive edit protection on the new binary. The new skill stops on older binaries to prevent an automatic downgrade.

Run `kn ingest --schema` at any time to print this contract directly from `kn`:

```json
{
  "schema_version": 3,
  "items": [
    {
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
