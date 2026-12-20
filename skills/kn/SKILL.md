---
name: kn
description: Run KeepNeuro verified project memory commands (/kn init, /kn ingest, /kn recall, /kn remember, /kn check, /kn status).
disable-model-invocation: true
---
<!-- keepneuro-managed-skill -->

# KeepNeuro (`/kn`)

Route the user's `/kn` (or `$kn`) invocation to the matching local `kn` CLI workflow. KeepNeuro makes zero outbound calls; never paste secrets into memory records.

## Subcommands

Parse the first token after `/kn`:

| Invocation | Action |
| :--- | :--- |
| `/kn` *(no args)* | Display this concise command table (`init`, `ingest`, `recall`, `remember`, `check`, `status`) and stop. |
| `/kn init [flags]` | Run `kn init` (pass through flags such as `--local`, `--global-hooks`, `--bootstrap`, `--ide <name>`), then run `kn status --json` to confirm `"healthy": true` and `"trusted": true`. |
| `/kn ingest [paths...]` | Run the grounded distillation workflow below to distill existing docs, specs, PDFs, DOCX, or code folders into SHA-256-pinned `.brain/wiki/*.md` pages. |
| `/kn recall <query>` | Run `kn recall "<query>" --strict` and cite exact `path:Lstart-Lend` lines returned. If strict mode abstains, retry once with `kn recall "<query>" --json` to inspect `verified` flags and note any unverified results honestly. |
| `/kn remember <text>` | Run `kn remember "<text>"` with `--kind decision\|solved\|rule` and `--evidence <paths>` whenever source files back the claim. |
| `/kn check [flags]` | Run `kn check` (supports `--staged`, `--changed`, `--strict`) and report every finding with both cited file ranges. |
| `/kn status` | Run `kn status --json` and `kn doctor`; summarize health, `state_mode`, indexed counts, and any warnings. |

## Grounded Distillation Workflow (`/kn ingest [paths...]`)

Use this when distilling an existing repository, documentation tree, PDF, or DOCX into `.brain/wiki/*.md`:

1. **Verify initialization:** Run `kn status --json`. If the repository is not initialized yet, run `kn init` first.
2. **Check the exact apply contract:** Run `kn ingest --schema` if you need the exact JSON schema and limits (`schema_version: 2`, max `128` items, max `32` evidence entries/item, max `8 MiB` JSON).
3. **Prepare bounded source packages:** Run:
   ```sh
   kn ingest <paths...> --prepare --max-tokens 12000 --max-files 64
   ```
   *(Omit `<paths...>` to default to `.`, or target specific high-value folders like `docs/` or `specs/` to avoid scanning noise.)*
4. **Paginate & inspect truncation:** If the returned JSON has `"truncated": true` and `"next_offset": N`, run the next page with `--offset N`. Check per-source `"truncated": true` flags and `"skipped"` counts; always disclose any partially extracted or skipped files in your final summary (never claim exhaustive coverage if sources were truncated or skipped).
5. **Emit verified batch JSON:** Synthesize concise, high-signal wiki pages under `.brain/wiki/<topic>.md` into a temporary JSON file (outside `.brain/`, e.g. OS temp dir). Every item MUST include:
   - `"schema_version": 2`
   - `"target_rel_path": ".brain/wiki/<name>.md"`
   - `"title"`, `"kind"` (e.g. `"wiki"`), and `"body"`
   - `"evidence"`: one or more grounded objects with exact `"path"`, `"sha256"` (from `source_sha`), verbatim `"excerpt"` present in that span, and either `"line_start"`/`"line_end"` (1-based lines for code/text, or 1-based paragraph range for `.docx`) or `"page"` (1-based page number for `.pdf`).
6. **Apply atomically & clean up:** Run `kn ingest --apply <tmp-json-path>`, then delete `<tmp-json-path>`.
   - If `kn ingest --apply` reports that files were written but incremental index sync failed, run `kn sync` instead of blindly re-applying.
7. **Verify:** Run `kn status` and summarize created `.brain/wiki/*.md` files, cited sources, and any truncated/skipped files.
