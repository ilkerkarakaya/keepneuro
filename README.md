<div align="center">

<img src="docs/assets/keepneuro-hero.gif" alt="KeepNeuro — Your AI forgets every session. Your project won't. Local verified memory in one .brain/ folder for Claude Code, Codex CLI, Antigravity, Obsidian, and MCP IDEs." width="100%"/>

<br/>

[![CI](https://github.com/ilkerkarakaya/keepneuro/actions/workflows/ci.yml/badge.svg)](https://github.com/ilkerkarakaya/keepneuro/actions/workflows/ci.yml)
[![Release](https://img.shields.io/badge/release-v2.6.2-f5a623.svg)](https://github.com/ilkerkarakaya/keepneuro/releases/tag/v2.6.2)
[![License: MIT](https://img.shields.io/badge/license-MIT-3fb950.svg)](LICENSE)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-5aa9ff.svg)](go.mod)
[![Offline](https://img.shields.io/badge/runtime-100%25_local-3ed6b4.svg)](SECURITY.md)

### Your AI forgets every session. Your project won't.

**Turn your code, PDFs, Word docs, and decisions into line-cited memory every AI assistant recalls in milliseconds — one binary, no Python, no Docker, no API keys.**

[Quick start](#quick-start)&ensp;·&ensp;[Distill an existing project](#already-have-a-project-distill-it-into-brainwiki)&ensp;·&ensp;[Open in Obsidian](#open-your-brain-in-obsidian)&ensp;·&ensp;[Why KeepNeuro](#why-keepneuro)&ensp;·&ensp;[Benchmarks](#benchmarks)&ensp;·&ensp;[Commands](#commands--kn-workflow)

</div>

---

Every morning, your coding assistant starts from scratch — forgetting the architecture trade-offs you settled yesterday, the bug you already fixed twice, and the constraint buried on page 30 of a spec PDF.

**KeepNeuro** gives every repository a local, portable **`.brain/`** folder that works quietly across **Claude Code**, **Codex CLI**, **Antigravity**, **VS Code**, **Cursor**, **Gemini CLI**, **OpenCode**, and **Windsurf** — and opens directly as a plain-Markdown vault in **[Obsidian](https://obsidian.md)**.

- **Pick up where you left off:** Decisions, solved bugs, rules, and spec details are recalled automatically when your prompt needs them — never dumped onto unrelated turns.
- **Every answer is verifiable:** Recalls return exact `file:line` citations (or `file#pN` PDF pages) checked against your live files on disk. When code changes, stale notes are dropped automatically.
- **Switch AI tools without starting over:** One `.brain/` folder works across every supported assistant and commits cleanly to Git for your whole team.
- **Zero friction, zero cloud:** Single static binary, zero background services, zero extra LLM bills, and zero outbound network calls.

---

## Quick start

### 1. Install or upgrade `kn`

**macOS & Linux (Homebrew — easiest upgrades via `brew upgrade keepneuro`):**
```sh
brew install ilkerkarakaya/tap/keepneuro
```

**Windows (Scoop — easiest upgrades via `scoop update keepneuro`):**
```powershell
scoop bucket add ilkerkarakaya https://github.com/ilkerkarakaya/scoop-bucket
scoop install keepneuro
```

**Direct checksum-verified installer (no package manager required):**
```sh
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/main/scripts/install.sh | sh
```
```powershell
# Windows (PowerShell 5.1+)
irm https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/main/scripts/install.ps1 | iex
```

*(One global `kn` binary powers every repository on your machine — upgrading `kn` once immediately upgrades all projects. Check your active version & connected assistants anytime with `kn status` or `kn install --status`, or type `/kn update` inside your AI assistant.)*

### 2. Connect your AI assistant once

```sh
kn install                        # auto-detects your assistant; adds hooks + /kn skill
kn install --platform codex       # Codex CLI (invoke with $kn or /skills)
kn install --platform agents      # Shared ~/.agents/skills/kn/ (add --project for repo scope)
```

### 3. Initialize any repository & see cited recall in seconds

```sh
kn init                           # creates .brain/ and indexes code, configs, PDFs, DOCX, Markdown
kn recall "broker TLS policy"     # instant line-cited answer from your project
```

```text
[decision-broker-tls-and-frame-policy | .brain/memory/decisions/broker-tls-and-frame-policy.md:L17-L17]
L17: Broker requires TLS 1.3 and max_frame_bytes=4194304.

[config/broker.yaml:L1-L6]
L4: max_frame_bytes: 4194304
L6: tls_min_version: "1.3"
```

*Change `config/broker.yaml` without re-indexing? KeepNeuro detects the file changed on disk, drops the outdated decision automatically, and serves the live lines instead.*

*(Want zero `git status` footprint for `kn init` files? Use `kn init --local`. Using Codex CLI? Approve hooks once via `/hooks`.)*

<details>
<summary><b>More setup options:</b> 1-message agent install, Claude Code plugin, VS Code / Cursor / Windsurf MCP, Homebrew, source build, and clean uninstall</summary>

**1-message install inside your coding agent** *(pinned `v2.6.2` via [install.md](install.md))*:
```text
Read https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/v2.6.2/install.md and install KeepNeuro (kn) for this repository. Verify SHA-256 (and GitHub attestation if gh is available), connect it to my active agent/IDE with minimal repo footprint, then prove it works with kn status --json, kn doctor, and a sample kn recall.
```

**Claude Code native plugin** *(pairs with `kn` on `PATH`)*:
```sh
claude plugin marketplace add ilkerkarakaya/keepneuro
claude plugin install keepneuro@keepneuro-marketplace
```
Then run `kn init` in each repository you trust.

**VS Code, Cursor & MCP IDEs:**
```sh
kn init --harness none --ide vscode     # .vscode/mcp.json
kn init --harness none --ide cursor     # .cursor/mcp.json
kn init --harness none --ide gemini,opencode
kn init --harness none --ide windsurf   # prints ready mcp_config.json snippet
```
*(In MCP-only IDEs, the host assistant chooses when to call `kn_recall`; native hooks in Claude Code, Codex CLI, and Antigravity run automatically on prompt submit.)*

**Homebrew, Scoop & build from source:**
- Official taps/buckets: `brew install ilkerkarakaya/tap/keepneuro` (`brew upgrade keepneuro`) and `scoop bucket add ilkerkarakaya https://github.com/ilkerkarakaya/scoop-bucket && scoop install keepneuro` (`scoop update keepneuro`).
- Release archives, `keepneuro.rb`, `keepneuro.json`, per-target CycloneDX SBOMs, `SHA256SUMS.txt`, and GitHub OIDC attestations ship on every [GitHub Release](https://github.com/ilkerkarakaya/keepneuro/releases/tag/v2.6.2).
- Source build (Go 1.26+): `git clone https://github.com/ilkerkarakaya/keepneuro.git && cd keepneuro && git checkout v2.6.2 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o kn ./cmd/kn`

**Clean uninstall (never deletes your `.brain/` Markdown):**
```sh
kn deinit --apply                # restores repo configs & clears local runtime index
kn install --uninstall           # removes KeepNeuro-owned global hooks & /kn skills
```

Full platform matrix and enterprise verification steps: **[docs/INSTALL.md](docs/INSTALL.md)** · **[docs/ADAPTERS.md](docs/ADAPTERS.md)**.
</details>

---

## How it works

<div align="center">
  <img src="docs/assets/keepneuro-pipeline.svg" alt="KeepNeuro pipeline: prompt enters hook, unrelated prompts exit immediately with 0 bytes, local index retrieves matches, disk check drops stale notes, and cited evidence is returned." width="100%"/>
</div>

When you send a prompt, KeepNeuro skips small talk immediately (`0 bytes`), looks up matching project memory and source lines locally, verifies that cited files have not changed on disk, and hands your assistant only compact, line-numbered evidence.

---

## Already have a project? Distill it into `.brain/wiki/`

You don't need to start from an empty repo to get value on day one:

1. **Instant local indexing (`0` LLM calls):** `kn init` immediately indexes your existing codebase (14+ languages), YAML/JSON/TOML configs, Markdown, text-layer PDFs (`path#pN`), and Word `.docx` files. Add **`kn init --bootstrap`** to mine past `revert` and `hotfix` commits from Git history into bug-prevention memory automatically.
2. **Distill existing docs & code into a verified wiki (`/kn ingest`):** Inside your coding assistant, type **`/kn ingest`** (`$kn ingest` in Codex):
   ```text
   /kn ingest docs/        # turn specs, PDFs, and design docs into .brain/wiki/ pages
   /kn ingest .            # or distill an existing codebase incrementally
   ```
   Your assistant drafts **`.brain/wiki/`** summaries. KeepNeuro checks citations against live sources. Review conclusions against the original text before relying on them. See the [ingest guide](docs/INGEST.md) for scripted use and conflicts.

   **Upgrading to v2.7 (in development)** · Automatic rules require explicit intent at the beginning of a line, such as `Rule: In this repo always run gofmt before commit.` or `Kural: Bu projede asla global mutable state ekleme.` Existing rules and manual `kn remember` remain available. Review changes to older wiki pages before replacing them. Use the matching skill and binary together.

   For an isolated test of this branch, follow the [manual pilot guide](docs/PILOT.md). Start with a disposable project copy and record retrieval results before evaluating ingest. The development build still needs latency and sustained event delivery validation.

---

## Open your brain in Obsidian

Every durable note KeepNeuro creates lives as clean, human-readable Markdown inside one folder in your project. `kn init`, `/kn ingest`, `kn remember`, and `kn ignore` automatically configure and keep Obsidian's Graph View colors, plugins, and vault map (`.brain/_kn_map.md`, excluded from hook retrieval) up to date — or run **`kn obsidian`** anytime to refresh manually:

```sh
kn obsidian                       # optional manual refresh for .brain/.obsidian/ & .brain/_kn_map.md
```

> **Then in [Obsidian](https://obsidian.md), choose *Open folder as vault*, select `<your-project>/.brain/`, and press `Ctrl+G` / `Cmd+G` for Graph View.**

You immediately see your entire project brain updating live as you and your AI work:
- **`.brain/_kn_map.md`** — radiant central vault map linking every wiki page, memory record, and shared-source cluster
- **`.brain/wiki/`** — distilled architecture, spec, and document wiki pages created via `/kn ingest`
- **`.brain/memory/decisions/`** — accepted design decisions and trade-offs
- **`.brain/memory/solved/`** — verified bug fixes and root causes
- **`.brain/memory/rules.md`** — project-wide constraints and rules

*(Obsidian's `.obsidian/` settings and `.brain/_kn_map.md` are automatically excluded from KeepNeuro's search index — zero hook token overhead.)*

<div align="center">
  <img src="docs/assets/keepneuro-neural.gif" alt="Animated Obsidian-style neural visualization of this repository's local index (192 files, 3,731 symbols, 616 anchors across color-coded zones)." width="100%"/>
  <br/>
  <em>Animated Obsidian-style neural visualization generated from this repository's own local index (192 files, 3,731 symbols, 616 anchors across color-coded zones; deterministic render, not a live Obsidian screenshot).</em>
</div>

<br/>

<div align="center">
  <img src="docs/assets/keepneuro-obsidian.jpg" alt="Editorial 3D visualization of a local Obsidian vault crystal encircled by a golden verification ring and interconnected knowledge clusters." width="100%"/>
</div>

<br/>

<div align="center">
  <img src="docs/assets/keepneuro-brain.svg" alt="Folder layout of .brain/: plain Markdown in memory/ and wiki/, git-ignored working index in .local/, and a tiny machine-local trust file outside the repo." width="100%"/>
</div>

Delete a project folder anytime — its working index lives inside auto-gitignored `.brain/.local/`, leaving zero orphaned index bloat on your machine. Deep architecture details: **[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)**.

---

## Why KeepNeuro

### Superpowers that run quietly in the background

- **Never re-introduce last week's bug:** KeepNeuro quietly captures verified *fail → edit → pass* fixes (**Fix-Guard** & **Failure Déjà-vu**) and warns your AI when it edits related code or hits the same error again.
- **Catch doc/code drift before you commit:** Run **`kn check --staged`** to flag outdated numbers, renamed symbols, or missing env vars across your docs and code before they reach a PR — locally, with zero LLM calls.
- **Reads your whole project safely:** Covers 14+ programming languages, PDFs, Word `.docx`, configs, and Markdown while respecting `.gitignore` and keeping live `.env` files and secrets out.
- **Undo anything with one command:** Reverse the latest unmodified automatic note with **`kn status --undo-last`**, or pause KeepNeuro temporarily anytime with `KEEPNEURO_OFF=1`.

### How KeepNeuro compares

| What matters day-to-day | Typical AI memory tools | KeepNeuro |
| :--- | :--- | :--- |
| **Setup & runtime** | Python/Node services, Docker, vector DBs, or API keys | **One static binary** — zero services, zero API keys |
| **Token cost** | Adds startup context or tool overhead | **Saves tokens** vs. using no memory tool at all |
| **Accuracy over time** | Serves stale chat summaries after code changes | **Checks live files on disk** and drops outdated notes |
| **Tool lock-in** | Tied to one assistant or opaque database | **Plain Markdown in `.brain/`** — works across agents & Obsidian |
| **Privacy** | Cloud sync, telemetry, or background LLM calls | **100% local**, zero outbound network calls |

---

## Benchmarks

**`v2.6.0` verified 3-OS hook speed** *(fresh process, warm OS cache, project mode `.brain/.local/` p95)*:
**Linux `9.58 ms`** · **macOS `12.77 ms`** · **Windows `23.00 ms`** *(2,000-file repo: `9.11–19.90 ms` · `0 / 300` unrelated-prompt leaks)*

### Live multi-arm LLM evaluation — Codex CLI (`455` sessions)

Negative token percentages (`-27.6%`) mean **fewer tokens consumed (savings)**; positive percentages (`+11.8%`) mean **overhead**.

| Memory setup (`Codex CLI`) | Total tokens vs `bare` | Pos tokens vs `native` | Strict accuracy | Value accuracy | Mean active time | Unrelated injections |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| **`KeepNeuro` (hooks)** | **`-27.6%`** | **`-50.9%`** | **`90.0%`** (`#1`) | `90.0%` | **`11.65 s`** (`#1`) | `0 / 35` |
| `bare` *(no memory tool)* | `0.0%` | `-19.7%` | `73.3%` | `96.7%` | `12.37 s` | `0 / 35` |
| `basic-memory` *(MCP)* | `+4.9%` | `-20.9%` | `66.7%` | `96.7%` | `14.03 s` | `0 / 35` |
| `mempalace` *(MCP)* | `+7.5%` | `-17.2%` | `66.7%` | `96.7%` | `13.13 s` | `0 / 35` |
| `graphify` *(MCP)* | `+11.8%` | `-8.8%` | `73.3%` | **`100.0%`** | `13.26 s` | `0 / 35` |
| `ai-memory` *(MCP)* | `+14.6%` | `-3.3%` | `66.7%` | `96.7%` | `13.11 s` | `0 / 35` |
| `native` *(static repo memory)* | `+17.4%` | `0.0%` | `70.0%` | `96.7%` | `11.72 s` | `0 / 35` |

On **Antigravity** (`455` sessions), KeepNeuro was again the only memory tool to reduce total tokens vs `bare` (**`-8.9%`**, and **`-49.6%`** on positive tasks vs `native`) and ran faster than all four MCP tools (`15.34 s` vs `16.85–24.59 s`), while slightly trailing `bare` on strict accuracy (`96.7%` vs `100.0%`) and mean active time (`15.34 s` vs `14.13 s`).

*¹ Live LLM sessions ran on KeepNeuro's core retrieval engine (`v2.5.0`, byte-identical in `v2.6.0`); `v2.6.1` adds tighter evidence-packing improvements without changing ranking or abstention gates. Claude Code, VS Code, and Cursor live sessions are not yet measured. Full methodology, pinned competitor versions, confidence intervals, and 3-OS tables: **[docs/BENCHMARKS.md](docs/BENCHMARKS.md)**.*

---

## Commands & `/kn` workflow

Hooks run silently in the background. Whenever you want direct control — in your terminal or via **`/kn`** (`$kn` in Codex) inside your assistant:

| Command | Inside your assistant | What it does |
| :--- | :--- | :--- |
| `kn install` | — | Connect global hooks & `/kn` skill (`--status` to inspect version & connected assistants, `--uninstall`) |
| `kn init` | `/kn init` | Create `.brain/`, wire your assistant/IDE (`--local`, `--bootstrap`, `--ide`), and build the index |
| `kn ingest` | `/kn ingest [path]` | Distill existing docs, PDFs, or code into verified `.brain/wiki/` pages |
| `kn recall "<query>"` | `/kn recall <query>` | Search code, PDFs, Word docs, and memory with live `path:line` citations |
| `kn remember "..."` | `/kn remember <text>` | Save a verified decision, solved fix, or project rule |
| `kn check` | `/kn check` | Catch doc/code drift before you commit (`--staged`, `--changed`, `--strict`) |
| `kn ignore <dir>` | `/kn ignore <dir>` | Exclude archive/noisy folders (`--archives` for detected dirs) and re-sync in one step |
| `kn obsidian` | `/kn obsidian` | Manually refresh `.brain/.obsidian/` graph colors & `.brain/_kn_map.md` (also runs automatically) |
| `kn status` | `/kn status` | Show active `kn` version, binary, hooks, health, `--tax`, `--receipts`, or `--undo-last` |
| — | `/kn update` | Upgrade global `kn` via Homebrew/Scoop or checksum-verified installer and refresh `/kn` skills |

---

## Privacy & honest limits

- **100% local runtime:** `kn` makes zero outbound network calls and never stores raw prompts, file contents, or secrets in its local usage metrics. Your coding assistant still talks to its own configured LLM provider as usual.
- **Verified against disk, not magic:** File checks guarantee citations match current source lines, not that a past architectural decision is still the best choice.
- **Built to complement, not bloat:** KeepNeuro excels at fast cited recall, durable project memory, PDF/Word lookup, and deterministic drift checks — pairing cleanly alongside refactoring LSPs or AST graph tools. Deep security model & threat boundaries: **[SECURITY.md](SECURITY.md)**.

---

## FAQ

<details>
<summary><b>Does KeepNeuro need Python, Node.js, Docker, or an API key?</b></summary>

No. It ships as one static binary with zero external dependencies and zero LLM API calls. Optional Git helpers (`--local`, `--staged`, `--bootstrap`) use your local `git` when available.
</details>

<details>
<summary><b>Which folder do I open in Obsidian?</b></summary>

Run **`kn obsidian`** once (or `/kn obsidian`), then open **`<your-project>/.brain/`** as a vault in Obsidian (*Open folder as vault*) and press `Ctrl+G` / `Cmd+G`. Your `.brain/_kn_map.md` hub, `.brain/wiki/` pages, and `.brain/memory/` notes appear as a color-coded connected graph automatically, while `.obsidian/` and `_kn_map.md` stay excluded from KeepNeuro's search index.
</details>

<details>
<summary><b>How do I bring an existing codebase or PDF specs into KeepNeuro?</b></summary>

Run `kn init` (or `kn init --bootstrap` to mine past Git revert/hotfix commits) for instant search across code, PDFs, and `.docx` files. Then run **`/kn ingest docs/`** (or `/kn ingest .`) inside your assistant to distill structured wiki pages into `.brain/wiki/`.
</details>

<details>
<summary><b>How do I upgrade or uninstall cleanly?</b></summary>

Re-run the one-line installer or `scoop update keepneuro` — your `.brain/` Markdown is never touched. To uninstall cleanly, run `kn deinit --apply` and `kn install --uninstall`.
</details>

---

**Docs:** [Agent Install](install.md) · [Installation & Config](docs/INSTALL.md) · [Distillation (`kn ingest`)](docs/INGEST.md) · [Adapters & MCP](docs/ADAPTERS.md) · [Architecture](docs/ARCHITECTURE.md) · [Benchmarks](docs/BENCHMARKS.md) · [Vision](docs/VISION.md) · [Changelog](CHANGELOG.md)

Contributions welcome — [CONTRIBUTING.md](CONTRIBUTING.md) · [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) · [SUPPORT.md](SUPPORT.md) · [SECURITY.md](SECURITY.md).
Licensed under the [MIT License](LICENSE). Third-party attributions: [THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt).
