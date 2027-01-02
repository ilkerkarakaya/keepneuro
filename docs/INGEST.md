# Wiki pages from documents (`kn ingest`)

There are two ways to distill the documents of a project.

| | `kn ingest` | `kn ingest --deep` |
| :--- | :--- | :--- |
| Who reads | `kn`, on your computer | The assistant you already use |
| Tokens | 0 | Shown first, and nothing starts before you agree |
| Result | A map: values, limits and links with their lines, and where documents differ | Wiki pages with sources that explain and compare |
| Stored in | `.brain/_kn_map/`, generated, not in Git | `.brain/wiki/`, yours to edit and commit |

> **Do I need this?** No. `kn init` already makes all documents searchable. Use `kn ingest` for an overview in Obsidian or with `kn map explain`, and `--deep` for a large or difficult set of documents.

## Without a model

```sh
kn ingest
```

It reads every document of the project completely, also PDF and Word files, and writes one page for each connected document, each name that several documents share, and each code folder. A page holds:

- lines with values, limits and conditions, quoted with their line or page and sorted under the title they stand below. Limits and operating conditions come before typical values. A page quotes about a quarter of its document, at most about 2,500 tokens. Nobody pays for them, because the pages are not sent to an assistant.
- documents that give different values for the same label. Check condition, variant and date before you call it an error.
- what the document cites, links to and mentions, and which notes cite it. Notes that were written from an older version of a document are listed apart.

Rules choose these lines. They cannot summarize, and plain prose without values gives few lines. In a [test](BENCHMARKS.md#documents-and-code-map-without-a-model) the pages held 78% of the measurements that a model had picked from the same documents. Your assistant does not read the map by itself, it finds the documents directly. Run `kn ingest` again after larger changes. Only pages that changed are written.

## With your assistant

```text
/kn ingest --deep                                 selected lines by subject
/kn ingest --deep docs/ --topic "thermal, heat sink"   your own subject, with other words for it
/kn ingest --deep --all                           read every document completely
```

KeepNeuro hands documents to the assistant, checks what it writes, and stores the result as pages with sources. `kn` itself never calls a model.

In a small folder, below about 20,000 tokens, the assistant reads the documents completely. In a larger project KeepNeuro first selects the lines that matter for each subject from all documents, so the assistant compares sources without reading everything. Subjects are names that several documents share, such as part numbers, and folders.

1. You see how many documents there are, how many tokens they need and how many PDF pages cannot be read. No text has been handed out at this point.
2. You agree, choose a smaller folder, or stop.
3. The assistant reads the documents in packages and writes pages. Finished pages are saved on the way.
4. At the limit it stops and asks. The next run continues where this one ended, also in the middle of a document. Documents that did not change are not read twice.

## Tokens

The preview counts exactly the text that `kn` hands out, at 3.5 bytes per token. The real count depends on the model and the language. The assistant's own work comes on top, because its context is sent again at every step. `kn` cannot see or limit that part, and it is usually the larger one. In a test with six short synthetic documents, reading by subject handed out 3,000 tokens and reading everything 25,000, while the whole sessions processed 640,000 and 803,000 tokens, most of them cached repeats. Both sessions found the three contradictions that we had planted.

Packages are plain text. Text that was already handed out is replaced by a reference, lines that repeat on every page are printed once, and long rows of drawing characters are shortened. On one set of 70 documents this took 337,000 tokens instead of 716,000 in the older JSON format, and every line could be restored.

The limit is 100,000 tokens. Change it with `--budget`.

### Selected lines or everything

A package about a subject takes up to 4,000 tokens. When `kn` chooses the subjects, all packages together take at most a fifth of what a complete reading would need. Your own `--topic` is not limited that way, and when there is nothing to select, `kn` offers the complete reading. `kn` prefers lines with values, limits and conditions that are not in the package yet, keeps the header row of tables, and lists places where documents give different values for the same label. This is done by rules, without a model, so it can miss things. The assistant can ask `kn recall` for more.

We compared the selection with 16 summary pages that a model had written earlier after reading the same 70 documents. Of the measurements in those pages that occur in the documents, the packages contained 53%. The same number of random lines about the subject contained 27%. Subjects whose name is in another language than the documents did worst, so give `--topic` the words that your documents use. The selection was tuned on this project, and other projects can differ.

After a subject was read, it is offered again only when a document about it is new, changed or removed, also when all older documents stayed the same. The preview then names the wiki pages to review.

## Commands

```sh
kn ingest                                    # map of all documents, without a model
kn ingest --deep docs/                       # preview, hands out nothing
kn ingest --deep docs/ --topic "noise"       # preview for your own subject
kn ingest --deep --all docs/                 # preview for reading everything
kn ingest --deep docs/ --start PLAN_ID       # approve exactly this plan
kn ingest --next                             # first package
kn ingest --next --received 1                # package 1 arrived, send the next one
kn ingest --coverage                         # what was read, cited or unreadable
kn ingest --apply notes.json                 # check and write pages
kn ingest --schema                           # format of notes.json
```

- **Approval.** A plan id belongs to one project, one set of files with their content, one way of reading with its subjects, one assistant, one limit and the progress so far. If any of them changes, the id no longer works and you preview again.
- **Held back text.** Sections that look like a secret or an instruction to an assistant are not handed out. The preview counts them and `--coverage` names the documents.
- **Lost packages.** Without `--received` the same package is sent again with the same text. It counts toward the limit again. If it does not fit any more, `kn` stops with exit code 3.
- **Long lines.** A line above 1,000 bytes, as in exported or minified data, is handed out in numbered parts. A document counts as read only after its last part. `--coverage` counts such parts as lines.
- **Approving twice.** The same plan can be approved again without harm. The tokens that were used stay counted. With other files, topics, another assistant or limit the old id is refused.
- **Code.** Source and configuration files are left out, because [`kn map`](#code-and-connections) covers their connections. `--all --code` adds them. `--restart` reads everything again.
- **File names.** The list of files is printed only when you run the preview yourself. When an assistant runs it, it gets totals per folder.
- **Exit code 3** means that a person has to decide: no approved plan, a changed source, or the limit.

`--coverage` keeps these apart: whether a document can be read, for how many subjects lines were selected from it, how much of it was handed out completely, how many notes cite it, and whether it is a copy of another file. Lines that were selected from an older version of a document are named apart. "Completely" leaves out the sections that `kn` held back. Handed out does not mean understood.

`--prepare` is the older way to get one JSON package without a run. It does not continue inside a document. Check `truncated` in its output.

## What is checked

| Check | Result |
| :--- | :--- |
| Path, hash, page or lines, and quoted text of every evidence entry | The whole batch is refused if one is wrong |
| Quote that crosses an unreadable character, cuts a number or drops its minus sign | Refused |
| Measurement in the page that no quote states for the same thing, with the same unit and sign | Written with a warning. Search results mark the value and do not call the page verified |
| Right number for another property (input or output), limit (typical or maximum), condition (25 °C or 85 °C), or for a part with a longer number, and a value that the quote forbids | Written with a warning, treated the same way |
| Value from an "Absolute Maximum Ratings" table that the page does not call a limit | Written with a warning |
| Page that someone edited by hand | Refused with `target_conflict` |

Units are converted, so a quote with 0.5 A supports 500 mA. A quote that says "supply 12 V, output 5 V" does not support "the output is 12 V". Small differences in wording are accepted, but the check can be too strict. Then quote the line that names the value. A statement that says its value was calculated or estimated is not checked, other values in the same line are. When a line names a part, only evidence about that part counts.

The check compares words, numbers and conditions. It knows common opposites in English and Turkish, but it does not understand sentences. In a test with 20 new pairs of sentences and tables it found 16 of 20 wrong statements and refused 1 of 20 right ones. The causes were fixed afterwards. When 23,390 values were copied word for word from real documents, it refused 45 of them. In 21 pages that assistants had written from real and synthetic documents, it marked 5 of 195 values, among them values whose unit the quote did not contain. So read new pages before you rely on them, and check limits in the source. `kn check` repeats these checks for stored pages, and reports pages that were written from an older version of a source.

Limits: 8 MiB and 128 pages per batch, 32 evidence entries per page, 20,000 files per scan. Targets must be `.md` files in `.brain/wiki/`. Symlinks and ignored paths are refused. A crash in the middle of a batch is rolled back or finished by the next run. If pages were written but indexing failed, run `kn sync`.

## Code and connections

```sh
kn map explain LM5164                # a part name, document, note, file or function
kn map path docs/spec.md lib/run.go  # how two of them connect
kn ingest                            # the same map as pages, kn obsidian refreshes them
```

The map is built locally without a model. `cites`, `links to` and `uses` are stated by the files themselves. `mentions` only means that a name occurs in a text. `kn map path` uses mentions only with `--names` and says so. A note whose quote is no longer in the source `cites an older version of` it, and such a link is not used for a path. Every `kn map` command updates the index first.

Go names are resolved by type, so methods with the same name are not mixed up. Python, JavaScript, TypeScript, C, C++, Java and Kotlin files are connected by their imports. Other languages have no code map yet.

The pages in `.brain/_kn_map/` are generated, stay out of Git and are never used as evidence. If you add text to one of them, KeepNeuro keeps your version. `kn deinit --apply` removes the unchanged ones.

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
      "kind": "topic",
      "body": "The broker enforces TLS 1.3 and caps frame payloads at 4 MiB.",
      "evidence": [
        {
          "path": "config/broker.yaml",
          "line_start": 1,
          "line_end": 6,
          "sha256": "<hash printed in the package, at least 16 digits>",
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
