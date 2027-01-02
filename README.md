<div align="center">

<img src="docs/assets/keepneuro-hero.gif" alt="KeepNeuro — Your AI forgets every session. Your project won't. Local verified memory in one .brain/ folder for Claude Code, Codex CLI, Antigravity, Obsidian, and MCP IDEs." width="100%"/>

# KeepNeuro

**Your AI forgets every session. Your project won't.**

[![CI](https://github.com/ilkerkarakaya/keepneuro/actions/workflows/ci.yml/badge.svg)](https://github.com/ilkerkarakaya/keepneuro/actions/workflows/ci.yml)
[![Release](https://img.shields.io/badge/release-v2.8.0-f5a623.svg)](https://github.com/ilkerkarakaya/keepneuro/releases/tag/v2.8.0)
[![License: MIT](https://img.shields.io/badge/license-MIT-3fb950.svg)](LICENSE)
[![Local-first](https://img.shields.io/badge/your_files-stay_local-3ed6b4.svg)](#privacy-and-limits)

[Quick start](#quick-start)&ensp;·&ensp;[Supported assistants](#supported-assistants)&ensp;·&ensp;[Daily use](#daily-use)&ensp;·&ensp;[Connections](#see-how-things-connect)&ensp;·&ensp;[Wiki and Obsidian](#build-a-project-wiki)&ensp;·&ensp;[Benchmarks](#benchmarks)&ensp;·&ensp;[Limits](#privacy-and-limits)

</div>

---

KeepNeuro gives your coding assistant a memory that lives in your repository. It finds the relevant code, documents and past decisions for each question and passes them to the assistant with file and line references.

- **Answers you can check.** Every result points to `file:line`, or to the page of a PDF. KeepNeuro reads the file again before it answers, so outdated text is dropped.
- **Reads what your project is made of.** Source code, Markdown, configuration files, Word files and PDFs. Tables in a PDF datasheet are found row by row.
- **Decisions that last.** Save why something was decided, how a bug was solved, or a project rule. The next session finds it.
- **Quiet by default.** Weak matches are skipped, so most unrelated prompts are left alone.
- **One local program.** No Python, Node.js, Docker, API key or background service. It works without a connection, and you can turn off its [daily version check](#privacy-and-limits).

Your notes are plain Markdown in one `.brain/` folder. They work across assistants, open in Obsidian and can be committed with your code.

---

## Quick start

### 1. Install

**macOS and Linux**
```sh
brew tap ilkerkarakaya/keepneuro https://github.com/ilkerkarakaya/keepneuro
brew install ilkerkarakaya/keepneuro/keepneuro
```

**Windows**
```powershell
scoop bucket add keepneuro https://github.com/ilkerkarakaya/keepneuro
scoop install keepneuro
```

No package manager? Use the [verified installer or a release archive](docs/INSTALL.md). You do not need Go.

### 2. Connect your assistant

```sh
kn install
```

This finds the assistants on your machine and adds the hooks and the `/kn` skill. Start a new assistant session afterwards. In Codex CLI, approve the hooks once with `/hooks`. Editors that use MCP, such as VS Code and Cursor, are [connected per project](#supported-assistants) instead.

### 3. Add a project

Run this inside a repository you trust:

```sh
kn init
```

That is all. Ask your assistant about the project as usual. It sends the extracts it receives to its own provider, like any other context.

### Try it in one minute

You can test the search without an assistant. In an empty folder, run `git init` and create `policy.md` with this content:

```markdown
# Payments

Refunds above 500 EUR need a second approval.
```

Then run:

```sh
kn init --harness none
kn recall "Which refunds need a second approval?"
```

```text
[policy.md:L1-L3]
L1: # Payments
L3: Refunds above 500 EUR need a second approval.
```

A line above the result tells the assistant how to use it. Change 500 to 200 in the file and ask again. The answer follows the file.

---

## What it looks like

**A question about a part.** The project has a datasheet and a later correction from the maker. The assistant receives both, so it can see that the table is no longer the last word:

```sh
kn recall "ZX4410 maximum operating input voltage"
```

```text
[docs/ZX4410_datasheet.md:L116-L120]
L116: ### Recommended Operating Conditions
L117: | Parameter | Min | Max | Unit |
L119: | Input voltage | 8 | 55 | V |
...
[docs/errata_2026.md:L80-L80]
L80: Correction for ZX4410 revision B: the maximum operating input voltage is 50 V, not 55 V.
```

The example is synthetic and shortened. For a PDF the source is the page, such as `[docs/driver.pdf#p5]`. A character that the PDF does not define is shown as `�` with a warning, because a lost decimal point would turn 1.2 into 12.

**A note that went stale.** You saved a decision with `--evidence policy.md`, and someone changed that file. KeepNeuro no longer presents the note as verified, and `kn check` lists documents whose numbers, names or quotes no longer fit.

---

## Supported assistants

| | Claude Code | Codex CLI | Antigravity | VS Code, Cursor, Gemini CLI, OpenCode, Windsurf |
| :--- | :---: | :---: | :---: | :---: |
| Finds evidence for your prompt | Automatic | Automatic | Automatic | When the assistant calls the tool |
| Notices changed, new and deleted files | Yes | Yes | Yes | At the next `kn sync` |
| Saves rules you mark with `Rule:` | Yes | Yes | Yes | No |
| Warns when you edit code behind a saved fix | Yes | Yes | No | No |
| Saves a fix after fail, edit, pass | Yes | No | No | No |
| Connection | Hooks or plugin | Hooks | Hooks | MCP |

Codex and Antigravity do not tell hooks whether a command succeeded, so KeepNeuro cannot confirm a fix there. Save it with `kn remember` instead. The Codex warning about saved fixes was tested with constructed events, not yet in a live session. [How each integration was tested](docs/ADAPTERS.md#what-each-assistant-supports).

| Platform | Architectures |
| :--- | :--- |
| Windows, macOS, Linux | `amd64` and `arm64` |

<details>
<summary><b>More setup options</b></summary>

**Let your assistant install it.** Paste this into the assistant:
```text
Read https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/v2.8.0/install.md and install KeepNeuro (kn) for this repository.
```

**Claude Code plugin**, as an alternative to `kn install`. It needs `kn` on your `PATH`:
```sh
claude plugin marketplace add ilkerkarakaya/keepneuro
claude plugin install keepneuro@keepneuro-marketplace
```

**Editors that use MCP:**
```sh
kn init --harness none --ide vscode     # also: cursor, gemini, opencode, windsurf
```
For Windsurf, copy the printed entry into its user settings.

**VS Code extension.** It adds search and "What Refers to This" to the editor and offers the search tool to Copilot. It is not in the Marketplace yet. See [how to build and install it](docs/ADAPTERS.md#vs-code-extension).

**Keep KeepNeuro out of `git status`:**
```sh
kn init --local
```
Files that Git already tracks stay visible.

**Verify a download, install offline or build from source:** see [Installation and configuration](docs/INSTALL.md).

</details>

---

## Daily use

Most of the work happens in the background. These commands cover the rest. Inside an assistant, use `/kn recall ...`, or `$kn` in Codex.

| Command | What it does |
| :--- | :--- |
| `kn init` | Sets up a project and builds its index |
| `kn recall "question"` | Searches code, documents and memory |
| `kn remember "text" --kind decision --evidence file` | Saves a decision, solution or rule with its source |
| `kn check` | Finds documents that no longer match the code, such as old numbers, renamed symbols or missing settings |
| `kn status` | Shows version, health and connected assistants |
| `kn benchmark` | Tests KeepNeuro on your own project |

```sh
kn remember "Refunds need a second approval because two of them were paid twice." --kind decision --evidence policy.md
```

The text is your own statement. The evidence links it to a file. If a cited source file changes, KeepNeuro stops presenting the old note as verified.

**Nothing found?** The search matches words. Try a file name, a function name or a term from the code. If a new file is missing, run `kn sync`. `kn status` shows whether the project is healthy.

<details>
<summary><b>All other commands</b></summary>

| Command | What it does |
| :--- | :--- |
| `kn update` | After you install a newer `kn`: updates assistant hooks, skills and all your projects to it |
| `kn install --status` | Shows connected assistants and anything that still uses an older version |
| `kn sync` | Updates the index now |
| `kn ignore <folder>` | Excludes a folder from the index |
| `kn supersede` | Replaces an old memory record with a newer one |
| `kn ingest` | Reads all documents on your computer and writes a map of their values, limits and links. No model, 0 tokens |
| `kn ingest --deep` | Shows what wiki pages written by your assistant would need, and asks first. `kn ingest --coverage` shows what was read and cited |
| `kn map explain <name>` | Shows what refers to a document, part, file or function |
| `kn map path <a> <b>` | Shows how two of them connect |
| `kn obsidian` | Refreshes the Obsidian map |
| `kn doctor` | Runs the health check |
| `kn status --undo-last` | Removes the last automatic note if you have not changed it |
| `kn deinit` | Previews removal from a project. Add `--apply` to remove |
| `kn mcp` | Runs the MCP server for editors |

Use `kn check --staged` before a commit and `kn check --strict` in CI. Set `KEEPNEURO_OFF=1` to pause KeepNeuro.

</details>

---

## See how things connect

```sh
kn map explain SafeJoin
```

```text
SafeJoin (code), declared in internal/security/paths.go
Used in 15 other files:
- internal/adapter/global_hooks.go L281
- internal/adapter/init.go L2013
...
```

`kn map explain` takes a function, file, document, note, or a name that several documents share, such as a part number. It answers questions like "what breaks if I change this" or "where is this part mentioned". `kn map path A B` shows how two of them connect.

The map is built on your computer without a model. It keeps two kinds of connection apart: what files state themselves (a citation, a link, code that uses other code), and names that merely occur in both texts. The second kind is only used when you add `--names`.

In Go, names are followed by type, so two methods with the same name are not mixed up. Python, JavaScript, TypeScript, C, C++, Java and Kotlin files are connected by their imports.

---

## See the difference in your own project

```sh
kn benchmark
```

This takes a few seconds and uses no model. It builds up to 60 questions from your files and shows how often the right file is found, how fast, and how many tokens the extract needs compared with opening the file.

```sh
kn benchmark --live
```

This asks your own Claude Code or Codex CLI three questions about your project, with and without KeepNeuro, and compares tokens, time and opened files. It shows the questions and asks before it starts, because it uses your quota. The assistant can read files but not change them. Add `--native` to include its built-in memory, or `--assistant antigravity`, which has no enforced read-only mode.

Three questions give an impression, not a proof. Our larger tests are [below](#benchmarks).

---

## How it works

<div align="center">
  <img src="docs/assets/keepneuro-pipeline.svg" alt="KeepNeuro pipeline: prompt enters hook, unrelated prompts exit immediately with 0 bytes, local index retrieves matches, disk check drops stale notes, and cited evidence is returned." width="100%"/>
</div>

`kn init` indexes source code, Markdown, YAML, JSON, TOML, Word files and PDFs that contain text. Each prompt is matched against this index. Matching files are checked on disk, and a short, line-numbered extract goes to the assistant. The index stays in `.brain/.local/` and is ignored by Git. For cloud-synced folders and network drives it is kept in your user profile instead.

<div align="center">
  <img src="docs/assets/keepneuro-brain.svg" alt="Folder layout of .brain/: plain Markdown in memory/ and wiki/, git-ignored working index in .local/, and a tiny machine-local trust file outside the repo." width="100%"/>
</div>

Read more in [Architecture](docs/ARCHITECTURE.md).

---

## Build a project wiki

```sh
kn ingest
```

This reads all documents of the project on your computer. It uses no model and sends nothing to an assistant:

```text
Read 6 documents on this computer. No model was used, 0 tokens.
Map: 6 documents, 1 shared names, 0 code folders in .brain/_kn_map (7 written, 0 removed)
```

Each document and each name that several documents share gets a page with its values, limits and conditions, its links and the line of every value. Places where documents give different values for the same thing are listed. `kn map explain NAME` shows the same for one name. Your assistant finds the documents by itself, so nothing else is needed for daily work.

### Let your assistant write the wiki

Rules can collect values, but they cannot explain or compare. For a large or difficult set of documents your assistant can read them and write short, cited pages:

```text
/kn ingest --deep
```

This uses its quota and sends text to its provider. That is why you see the size first:

```text
Preview only. No source text was handed out.
Documents: 6
Goes to claude: about 3538 tokens in 1 package, selected lines by subject
One package holds selected lines about one subject: ZX4410
Reading every document instead (--all): about 25407 tokens
Limit: 100000 tokens
The assistant's own work comes on top: its context is sent again at every step.
```

Nothing is handed out before you agree. In a larger project KeepNeuro picks the lines about each subject from all documents, so the assistant compares sources without reading everything. `--deep --all` reads every document completely and costs the most. Reading stops at the limit and can continue later. When a new document speaks about a subject, only that subject is offered again.

KeepNeuro checks that every quoted passage exists in the source, and warns about measurements that no quote states for the same thing with the same unit and sign. It cannot check that a summary is right, so review new pages. Pages that you edited by hand are not overwritten. The [ingest guide](docs/INGEST.md) covers conflicts and scripted use.

### Open it in Obsidian

In [Obsidian](https://obsidian.md), choose *Open folder as vault* and select `<your-project>/.brain/`. Press `Ctrl+G` or `Cmd+G` for the graph.

`kn ingest` writes the map for it, and `kn obsidian` refreshes the map later. It connects your notes with the documents they cite, names that several documents share, such as part numbers, and the folders of your code.

<div align="center">
  <img src="docs/assets/keepneuro-neural.gif" alt="Animated Obsidian-style neural visualization of a KeepNeuro index with color-coded zones." width="100%"/>
  <br/>
  <em>Animation generated from a KeepNeuro index. It is not an Obsidian screenshot.</em>
</div>

<br/>

<div align="center">
  <img src="docs/assets/keepneuro-obsidian.jpg" alt="Editorial 3D visualization of a local Obsidian vault crystal encircled by a golden verification ring and interconnected knowledge clusters." width="100%"/>
  <br/>
  <em>Illustration.</em>
</div>

---

## Benchmarks

Each assistant answered 30 project questions and 35 unrelated prompts in three setups: with KeepNeuro 2.7.0, without a memory tool, and with its own built-in memory. That is 585 sessions on two small synthetic repositories, run in December 2026. Version 2.8.0 has not been measured with assistants yet.

| | | KeepNeuro | No memory tool | Built-in memory |
| :--- | :--- | :---: | :---: | :---: |
| **Claude Code** | Correct answer with a valid citation | **30 / 30** | 24 / 30 | 22 / 30 |
| | Total tokens compared with no tool | **33% fewer** | – | 6% more |
| | Median time per question | **4.7 s** | 6.6 s | 6.4 s |
| **Codex CLI** | Correct answer with a valid citation | **30 / 30** | 23 / 30 | 22 / 30 |
| | Total tokens compared with no tool | **32% fewer** | – | 2% fewer |
| | Median time per question | **8.3 s** | 13.2 s | 13.2 s |
| **Antigravity** | Correct answer with a valid citation | 30 / 30 | 29 / 30 | 30 / 30 |
| | Total tokens compared with no tool | **32% fewer** | – | 3% fewer |
| | Median time per question | **15.8 s** | 17.5 s | 17.9 s |

On the project questions alone, KeepNeuro used 44 to 47% fewer tokens.

**On a larger project it had never seen.** We then ran 30 other questions about a synthetic repository with 505 files, once, after all changes were final.

| | KeepNeuro | No memory tool | Built-in memory | KeepNeuro tokens compared with no tool |
| :--- | :---: | :---: | :---: | :---: |
| **Claude Code** | **29 / 30** | 22 / 30 | 22 / 30 | **51% fewer** |
| **Codex CLI** | **25 / 30** | 22 / 30 | 23 / 30 | **51% fewer** |
| **Antigravity** | **29 / 30** | 28 / 30 | 28 / 30 | **56% fewer** |

The first three columns count correct answers with a valid citation.

**What this shows.** KeepNeuro mainly helps the assistant cite the right source and use fewer tokens. Without it the assistants also found nearly every answer, but often without a source. Most saved tokens are cheap cached input, so the cost falls less: in the first test 18% on Codex, 10% on Claude Code and 1% on Antigravity.

<details>
<summary><b>Other memory tools</b></summary>

Same questions and models. Each tool is compared with the assistant without a tool on the day it was measured, because the assistants change over time.

| | Measured | Codex: cited answers | Codex: tokens | Antigravity: cited answers | Antigravity: tokens |
| :--- | :--- | :---: | :---: | :---: | :---: |
| KeepNeuro 2.7.0 | 30 Dec 2026 | **30 / 30** | **−32%** | **30 / 30** | **−32%** |
| [Graphify](https://github.com/Graphify-Labs/graphify) 0.9.137 | 29 Dec 2026 | 21 / 30 | +11% | 29 / 30 | +13% |
| [Basic Memory](https://github.com/basicmachines-co/basic-memory) `1dfd148` | 16 Dec 2026 | 20 / 30 | +5% | **30 / 30** | +88% |
| [MemPalace](https://github.com/MemPalace/mempalace) 3.12.0 | 16 Dec 2026 | 20 / 30 | +7% | **30 / 30** | +31% |
| [AI Memory](https://github.com/akitaonrails/ai-memory) 3.7.5 | 16 Dec 2026 | 20 / 30 | +15% | **30 / 30** | +80% |

KeepNeuro 2.7.0 was improved after an earlier run on these questions, the other tools were not. They have other strengths, such as graph exploration or notes across projects, that this test does not measure. On Codex the assistant rarely called them.

</details>

**Limits.** We wrote the questions ourselves, and with 30 of them small differences are not meaningful. The first test is not fully independent, because KeepNeuro was improved after an earlier run on it. No unrelated prompt received project text in these repositories. In five larger real projects, about one in fourteen general requests, such as "undo my last commit", still did. VS Code, Cursor and the other MCP editors have not been measured. Methods, confidence intervals and all results are in [Benchmarks](docs/BENCHMARKS.md).

---

## Privacy and limits

**What stays local.** Your files, questions and usage counters never leave your computer through `kn`, and there is no telemetry service. `kn` uses the network for one thing: about once a day it asks GitHub for the number of the newest version, and it downloads that version when you say yes. Without a connection it tries again after an hour. The request says nothing about you or your project. Set `KEEPNEURO_NO_UPDATE_CHECK=1` to turn it off. `kn status` shows whether it is on. It respects `.gitignore` and skips `.env` files and known secret formats. Usage counters stay on your machine and contain no prompts or file contents. Your assistant still sends its context, including the extracts it receives, to its own provider.

**What to expect:**

- **Search matches words, not meaning.** A question in one language rarely finds text or code in another unless they share terms.
- **Verified means current, not correct.** A citation proves that the text is in the file now. It does not prove that a decision or summary is right.
- **Scanned PDFs are not supported.** There is no OCR. Characters that a PDF does not define are shown as `�`.
- **The code map works on files.** Outside Go it knows imports, but not which function calls which. Other languages, such as Rust and C#, are searchable but not in the map.
- **Binaries are not code-signed.** Windows SmartScreen or macOS Gatekeeper may warn you. Releases include checksums, SBOMs and GitHub build attestations that you can [verify](docs/INSTALL.md#verify-sha-256-checksum--extract).

See the [security policy](SECURITY.md) for the threat model and for reporting a vulnerability.

---

## FAQ

<details>
<summary><b>How do I upgrade?</b></summary>

```sh
kn update
```

It looks for a newer version, asks you, checks the download and installs it. Then it updates hooks, skills and every project on your computer. With Homebrew or Scoop, `kn update` shows their command instead, for example `brew upgrade keepneuro`.

You do not have to look for new versions. Your assistant or the terminal asks you when there is one, at most once a day. Version 2.7.0 and older cannot do this yet, so run the [installer](#1-install) once to get there. Your notes, settings and usage data are kept. Codex asks you to approve changed hooks once with `/hooks`.

Coming from 2.6? Read the [2.7.0 upgrade note](CHANGELOG.md#270---2026-12-30).
</details>

<details>
<summary><b>How do I remove it?</b></summary>

Run `kn deinit --apply` in each project, then `kn install --uninstall` once. Your Markdown notes stay in `.brain/` until you delete them. Finally remove the program with `brew uninstall keepneuro` or `scoop uninstall keepneuro`.
</details>

<details>
<summary><b>Can a team share the memory?</b></summary>

Yes. Review the notes and wiki pages for private content, then commit `.brain/`. The index is excluded automatically and each developer builds their own with `kn init`. Notes are ordinary Markdown, so conflicts are resolved like any other file. KeepNeuro ignores a record with an open conflict until you fix it.
</details>

<details>
<summary><b>Does it slow down my assistant?</b></summary>

A hook starts, searches and exits for each prompt. On a Windows 11 desktop this took about 50 ms at the median and 55 to 100 ms at the 95th percentile, depending on what else was running. On GitHub's Linux, Windows and macOS runners the 95th percentile was 13, 42 and 31 ms.
</details>

---

**Documentation:** [Installation](docs/INSTALL.md) · [Assistants and MCP](docs/ADAPTERS.md) · [Wiki pages](docs/INGEST.md) · [Architecture](docs/ARCHITECTURE.md) · [Benchmarks](docs/BENCHMARKS.md) · [Changelog](CHANGELOG.md)

[Contributing](CONTRIBUTING.md) · [Support](SUPPORT.md) · [Security](SECURITY.md) · [Code of conduct](CODE_OF_CONDUCT.md)

KeepNeuro is available under the [MIT License](LICENSE). Third-party notices are in [THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt).
