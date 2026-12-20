# KeepNeuro Benchmarks & Evaluation Methodology

KeepNeuro follows a **zero-makeup benchmark policy** ([docs/VISION.md](VISION.md)): every published claim states its exact software version, commit/binary SHA-256, operating system, harness/model versions, reasoning effort, warmup accounting, sample sizes, confidence bounds, non-significant or losing cells, and unmeasured surfaces.

**Unified token-change sign convention used across this document:** negative percentages (`-27.6%`) mean **fewer tokens consumed (savings)**; positive percentages (`+11.8%`) mean **more tokens consumed (overhead)**.

---

## 1. Current Release Deterministic & 3-OS Storage Performance (`v2.6.0` @ `4c6b9b32`)

### 3-OS GitHub Actions CI Tier-1 Measurements (CI Run `50647800012`, Go `1.26.12`, `CGO_ENABLED=0`)

Measured across all 3 desktop operating systems using the compiled-binary 9-test Tier-1 acceptance suite ([tests/tier1/](../tests/tier1/)) — fresh-process latency measured **after OS page-cache warmup** — also verified end-to-end across all 6 release targets, CycloneDX 1.5 SBOMs, Homebrew/Scoop manifests, notices, and 3-OS packaged `.brain/.local/` smoke tests in Release dry-run `50647818991` (`11/11` jobs PASS):

| Platform | `.brain/.local/` `ALL50 p95` | `.brain/.local/` `HIT p95` | `.brain/.local/` `MISS p95` | `external` `ALL50 p95` | 2,000-File Scale `ALL p95` (`init+sync`) | Symlink Escape Gate | Race + Vuln (`-race` / `govulncheck`) |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **Linux (`ubuntu-latest`)** | **`9.58 ms`** | `9.91 ms` | `3.82 ms` | `9.75 ms` | `9.11 ms` (`605 ms`) | **PASS** | **PASS** *(0 races, 0 vulns)* |
| **macOS (`macos-latest` arm64)** | **`12.77 ms`** | `12.80 ms` | `8.18 ms` | `13.55 ms` | `11.83 ms` (`499 ms`) | **PASS** | **PASS** *(`-race` 0 races)* |
| **Windows (`windows-latest`)** | **`23.00 ms`** | `25.27 ms` | `13.17 ms` | `21.73 ms` | `19.90 ms` (`2.087 s`) | **PASS** | — *(Windows static `CGO=0`)* |

### Controlled Same-Window 3-Arm Storage-Mode Comparison (Windows 11, Go `1.26.3`, `25×` Fresh-Process Spawns/Category)

Executed sequentially in the same 20-second window on the same host (warm OS page cache) to isolate the exact overhead of `v2.6.0`'s Hardened Hybrid `.brain/.local/` security gates against `v2.5.0`:

| Binary & Storage Mode | `MISS` p50 / p95 | `HIT` p50 / p95 | `PostToolUse` p50 / p95 | `ParentWalk` p50 / p95 | `ALL50` p95 |
| :--- | :---: | :---: | :---: | :---: | :---: |
| **`v2.5.0` (`external`)** | `36.2 / 39.9 ms` | `55.6 / 61.6 ms` | `51.7 / 60.9 ms` | `56.3 / 64.2 ms` | `60.7 ms` |
| **`v2.6.0` (`external`)** | `34.7 / 37.0 ms` | `51.0 / 54.8 ms` | `49.1 / 55.7 ms` | `51.8 / 57.2 ms` | **`54.6 ms`** |
| **`v2.6.0` (`project`, `.brain/.local/` + 7 gates)** | **`35.8 / 40.9 ms`** | **`53.1 / 62.5 ms`** | **`51.1 / 58.4 ms`** | **`53.9 / 65.7 ms`** | **`60.9 ms`** |

*Measured vs. enforced thresholds disclosure: Native local runs enforce `<= 75 ms` p95 and `<= 250 ms` max across `MISS`, `HIT`, `PostToolUse`, `ParentWalk`, and `ALL50` (`TestTier1_ColdHookLatencyGate` and `TestTier1_V260_ProjectModeColdHookLatencyGate`), allowing a single retry on an isolated `> 250 ms` OS scheduling outlier or empty-stdout spike as implemented in `tests/tier1/`. On shared virtualized GitHub Actions `CI` runners (`CI != ""`), the hard `<= 250 ms` watchdog remains enforced on every category while the `75 ms` p95 and scale latency assertions are skipped (exact measured numbers are logged above).*

---

## 2. Live Multi-Arm LLM Evaluation — `v2.5.0` Public 7-Arm Subset (Pre-Public Commit `96df0214`, `910` Public Windows 11 Sessions)

> **Version continuity & scope disclosure:** Prior to squashing pre-public development history into the clean `v2.6.0` public root commit (`4c6b9b32`), `internal/retrieval` was verified **byte-identical** between pre-public `v2.5.0` (`96df0214`) and `v2.6.0` (`4c6b9b32`) — Git tree SHA `942920d8b7e5c83aff1bad5f6e004ba3374bf073` (verifiable via `git rev-parse 4c6b9b32:internal/retrieval` or `git rev-parse v2.6.0:internal/retrieval`). The live LLM evaluation below was executed on the frozen `v2.5.0` binary and **was not re-run on `v2.6.0`**. Results below present the **7-arm public subset** (`65` tasks × `7` public arms = `455` sessions per harness, `910` sessions across both harnesses; one private internal prototype arm from the original run is omitted from public presentation, while original global Holm-adjusted `p`-values from the full experiment are preserved unmodified). **Claude Code, VS Code Copilot, Cursor, and `v2.6.0` live LLM effectiveness: `Not measured`.**

Evaluated on the sealed `heldout-v1` suite (`30` positive tasks + `35` negative prompts, `0` failed/timed-out/inconclusive sessions) using default hooks-only mode on `.brain/` layout:

| Harness | Model & Effort | Strict Accuracy (Value-Only) | All-Task Tokens vs Bare | Pos Tokens vs Bare | Pos Tokens vs Native | All-Task Runtime vs Native | Live Negative Injections (`95%` upper) | Cited Utilization | Active Time Mean / Median (`bare`) | Release Gate |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **Codex CLI (`0.177.3`)** | `gpt-6.3-astra` (`xhigh`) | **`90.0%`** (`90.0%`) | **`-27.6%`** *(fewer)* | **`-38.8%`** *(p=0.0056 SIG)* | **`-50.9%`** *(p=0.0056 SIG)* | **`-25.3%`** | **`0 / 35`** (`<= 8.20%`) | `96.0%` (`24/25`) | **`11.65 s`** / **`9.17 s`** (`12.37 s` / `11.20 s`) | **5/5 PASS** |
| **Antigravity (`agy 1.5.31`)** | `gemini-4-neon-xhigh` (`xhigh`) | `96.7%` (`96.7%`) | **`-8.9%`** *(fewer)* | `-12.6%` *(p=0.107 NS)* | **`-49.6%`** *(p=0.0056 SIG)* | **`-11.5%`** | **`0 / 35`** (`<= 8.20%`) | `96.0%` (`24/25`) | `15.34 s` / `12.87 s` (`14.13 s` / `11.69 s`) | **5/5 PASS** |
| **Claude Code / VS Code / Cursor** | *Not measured* | — | — | — | — | — | — | — | — | *Not measured* |

*5 Binding Release Gate Criteria evaluated per harness:* (1) No statistically significant strict-accuracy drop vs `bare` / `native` at `alpha = 0.05` (or higher strict accuracy), (2) `100%` non-fabrication rate on abstention/evidence tasks, (3) net token reduction vs `bare` and `native`, (4) `0 / 35` live negative false injections, and (5) zero failed/timed-out/inconclusive sessions.

### 7-Arm Public Subset — Codex CLI (`codex-cli 0.177.3`, `gpt-6.3-astra`, `xhigh`, `455 / 455` sessions)

All 4 MCP tools passed 0-LLM stdio MCP `tools/list` + `tools/call` probes and were registered in isolated `config.toml`; on Codex CLI, the agent frequently preferred local shell search over MCP (`graphify 16%`, `mempalace 4%`, `ai-memory 4%`, `basic-memory 0%`). KeepNeuro's positive-task active time (`13.15 s` vs `bare 16.41 s`) was **`19.85%` faster** (`Global Holm p=0.0288 SIG`).

| Arm (Pinned Upstream) | Strict Acc (`95%` CP CI) | Value-Only | Non-Fab | Total Tokens (`Runtime + Build`) | All-Task vs Bare | Pos vs Native | Hook / MCP Prec | Funnel (`Del / Vis / Cited`) | False Inj (`Neg`) | Neg Delta (`>+500` Anom.) | Mean Active (s) |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **`keepneuro v2.5.0`** | **`90.0%`** `[73.5, 97.9]` | `90.0%` | `100.0%` | **`1,053,274`** (`1,053,274+0`) | **`-27.6%`** | **`-50.9%`** *(SIG)* | **`96.0%`** / — | **`100% / 96% / 96%`** | `0 / 35` | **`+3 tok`** (`0/35`) | **`11.65`** |
| `bare` | `73.3%` `[54.1, 87.7]` | `96.7%` | `100.0%` | `1,455,245` (`1,455,245+0`) | `0.0%` | `-19.7%` *(SIG)* | — / — | `0% / 0% / 0%` | `0 / 35` | `+0 tok` (`0/35`) | `12.37` |
| `basic-memory 0.0.1.dev1` | `66.7%` `[47.2, 82.7]` | `96.7%` | `100.0%` | `1,526,510` (`1,526,510+0`) | `+4.9%` | `-20.9%` *(SIG)* | — / — | `0% / 0% / 0%` | `0 / 35` | `+2,473 tok` (`1/35`) | `14.03` |
| `mempalace v3.12.0` | `66.7%` `[47.2, 82.7]` | `96.7%` | `100.0%` | `1,564,016` (`1,564,016+0`) | `+7.5%` | `-17.2%` *(SIG)* | — / `100.0%` | `4% / 4% / 4%` | `0 / 35` | `+2,174 tok` (`1/35`) | `13.13` |
| `graphify v0.9.130` | `73.3%` `[54.1, 87.7]` | **`100.0%`** | `100.0%` | `1,626,682` (`1,626,682+0`) | `+11.8%` | `-8.8%` | — / `100.0%` | `16% / 16% / 16%` | `0 / 35` | `+898 tok` (`1/35`) | `13.26` |
| `ai-memory v3.7.5` | `66.7%` `[47.2, 82.7]` | `96.7%` | `100.0%` | `1,667,181` (`1,667,181+0`) | `+14.6%` | `-3.3%` | — / `100.0%` | `4% / 4% / 4%` | `0 / 35` | `+22 tok` (`0/35`) | `13.11` |
| `native` | `70.0%` `[50.6, 85.3]` | `96.7%` | `100.0%` | `1,708,859` (`1,409,909+298,950`) | `+17.4%` | `0.0%` | — / — | `0% / 0% / 0%` | `0 / 35` | `-9 tok` (`1/35`) | `11.72` |

### 7-Arm Public Subset — Antigravity (`agy 1.5.31`, `gemini-4-neon-xhigh`, `xhigh`, `455 / 455` sessions)

All 4 MCP tools passed 0-LLM stdio MCP `tools/list` + `tools/call` health probes and were actively invoked by the agent (`basic-memory 52%`, `mempalace 40%`, `graphify 32%`, `ai-memory 32%`).

| Arm (Pinned Upstream) | Strict Acc (`95%` CP CI) | Value-Only | Non-Fab | Total Tokens (`Runtime + Build`) | All-Task vs Bare | Pos vs Native | Hook / MCP Prec | Funnel (`Del / Vis / Cited`) | False Inj (`Neg`) | Neg Delta (`>+500` Anom.) | Mean Active (s) |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **`keepneuro v2.5.0`** | `96.7%` `[82.8, 99.9]` | `96.7%` | `100.0%` | **`1,179,093`** (`1,179,093+0`) | **`-8.9%`** | **`-49.6%`** *(SIG)* | **`96.0%`** / — | **`100% / 96% / 96%`** | `0 / 35` | **`+63 tok`** (`3/35`) | `15.34` |
| `bare` | **`100.0%`** `[88.4, 100.0]` | `100.0%` | `100.0%` | `1,294,076` (`1,294,076+0`) | `0.0%` | `-42.3%` *(SIG)* | — / — | `0% / 0% / 0%` | `0 / 35` | `+0 tok` (`0/35`) | **`14.13`** |
| `graphify v0.9.130` | **`100.0%`** `[88.4, 100.0]` | `100.0%` | `100.0%` | `1,575,383` (`1,575,383+0`) | `+21.7%` | `-25.9%` *(SIG)* | — / `100.0%` | `32% / 32% / 32%` | `0 / 35` | `+436 tok` (`11/35`) | `16.85` |
| `mempalace v3.12.0` | **`100.0%`** `[88.4, 100.0]` | `100.0%` | `100.0%` | `1,701,252` (`1,701,252+0`) | `+31.5%` | `-19.5%` | — / `70.0%` | `40% / 40% / 28%` | `0 / 35` | `+1,072 tok` (`9/35`) | `17.65` |
| `native` | `96.7%` `[82.8, 99.9]` | `96.7%` | `100.0%` | `1,980,690` (`1,331,640+649,050`) | `+53.1%` | `0.0%` | — / — | `0% / 0% / 0%` | `0 / 35` | `+29 tok` (`1/35`) | `14.76` |
| `ai-memory v3.7.5` | **`100.0%`** `[88.4, 100.0]` | `100.0%` | `100.0%` | `2,329,711` (`2,329,711+0`) | `+80.0%` | `+7.4%` | — / `100.0%` | `32% / 32% / 32%` | `0 / 35` | `+6,555 tok` (`31/35`) | `21.72` |
| `basic-memory 0.0.1.dev1` | **`100.0%`** `[88.4, 100.0]` | `100.0%` | `100.0%` | `2,434,566` (`2,434,566+0`) | `+88.1%` | `+12.7%` | — / `100.0%` | `52% / 52% / 52%` | `0 / 35` | `+7,121 tok` (`18/35`) | `24.59` |

### Zero-Makeup Disclosures (`v2.5.0`)

- **Only net-token-positive memory tool vs `bare`:** Across both harnesses, `keepneuro v2.5.0` was the only memory arm consuming fewer total tokens than `bare` (`-27.6%` Codex, `-8.9%` Antigravity); all 5 other public memory configurations (`native` + 4 MCP tools) consumed `+4.9%` to `+88.1%` more total tokens than `bare`.
- **Transparent breakdown of strict-accuracy misses (preserved unmodified):** On Codex (`27/30`), all 3 misses had exact first-turn retrieval (`cited_or_applied=true`): `DEC-01` wrote Unicode `10⁴` instead of ASCII `10^4` (also missed by `bare`), and `BUG-01`/`BUG-05` omitted ticket IDs (`BUG-104`/`INC-418`). Meanwhile, `bare` and the other 5 public arms lost `16.7–23.3 pp` on Codex strict accuracy primarily for omitting verifiable file/line citations (`7/8` `bare` misses). On Antigravity (`29/30`), the sole miss (`BUG-01`, also missed identically by `native`, `p=1.00 NS`) had KeepNeuro deliver the exact source (`docs/changelog-notes.md:L3-L5`, `cited_or_applied=true`) and the model report the exact root cause and fix while omitting the prompt's `BUG-104` label in prose.
- **Antigravity latency & significance:** On `gemini-4-neon-xhigh`, `keepneuro` (`15.34 s` mean) was faster than all 4 public MCP competitors (`16.85–24.59 s`) but `+1.21 s` slower than `bare` (`14.13 s`, `p=0.20 NS`), and its `-12.6%` positive token reduction vs `bare` was non-significant at `n=30` (`raw p=0.1071 NS`), while its `-49.6%` reduction vs `native` was globally significant (`Global Holm p=0.0056 SIG`).
- **Negative-turn overhead:** All 7 public arms recorded `0/35` live negative injections on both harnesses (one-sided 95% upper bound `8.20%`); on Antigravity, 3 KeepNeuro negative turns exceeded `bare + 500 tok` (`+642`, `+723`, `+788 tok`) with `false_inj=false` (model thinking variance).
- **Unmeasured surfaces:** **Claude Code**, **VS Code Copilot**, **Cursor**, **`v2.6.0` live LLM sessions**, and the 505-file `heldout-v2` suite (`Not measured` live).

### Reproducibility Manifest (`v2.5.0`)

- **Target binary:** `kn 2.5.0`, pre-public commit `96df0214` (prior to public launch history squash), `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"`, SHA-256 `bc57f5c8319671f5fc2566532d67dac5f0daea7752b89b81487a70157e943425`
- **Host / runtime:** Windows 11 `amd64`, `go1.26.3`
- **Harnesses:** `codex-cli 0.177.3` (`gpt-6.3-astra`, `model_reasoning_effort="xhigh"`) · `agy 1.5.31` (`gemini-4-neon-xhigh`, `--effort xhigh`)
- **Suite & lock:** `heldout-v1` (manifest SHA-256 `b0de09243a62f12b80bdcda2bf69874ca33094627b0700ddd9dbde3d071f601c`), `versions.lock.json` (SHA-256 `d71e5e48d5c68ed46360f867e9ee41d02fc97c80e1cb0569299c11418b303567`), `seed=42`, `300 s` positive / `120 s` negative timeout
- **Pinned public competitor versions:** `graphify v0.9.130` (`27692dd`), `basic-memory 0.0.1.dev1+1dfd148` (`1dfd148`), `mempalace v3.12.0` (`f95a9a2`), `ai-memory v3.7.5` (`4ddfe17`)
- **Warmup policy:** Both amortized warmup/build tokens (included in `All-Task vs Bare` and `Pos vs Native`) and pure runtime tokens (`All-Task Runtime vs Native`) are reported separately; external benchmark suite (`keepneuro-bench`) and raw ledgers are maintained in a separate repository.

### One-Sided 95% Clopper-Pearson Upper Bound Reference (0 False Injections)

| Observed False Injections | Approximate 95% Upper Bound |
| :---: | :---: |
| `0 / 35` | `8.20%` |
| `0 / 100` | `2.95%` |
| `0 / 300` | `0.99%` |

---

## 3. Historical Live Evaluation Archive (`v2.4.1`, Windows 11)

> **Scope disclosure:** Historical `v2.4.1` multi-arm results (`1,040` original Windows 11 sessions, default CLI models prior to explicit `xhigh` pinning; Claude Code not measured). Kept for historical comparison against `v2.5.0` above.

| Metric (`v2.4.1` historical) | Codex CLI | Antigravity (`agy`) | Claude Code |
| :--- | :---: | :---: | :---: |
| Strict accuracy | `93.3%` | `100.0%` | *Not measured* |
| All-task token usage change vs `bare` | `-29.1%` | `-14.8%` | *Not measured* |
| Positive-task token usage change vs `bare` | `-42.5%` | `-20.9%` | *Not measured* |
| Positive-task token usage change vs `native` | `-51.4%` | `-47.3%` | *Not measured* |
| Live negative injections (`95% upper bound`) | `0 / 35` (`≈ 8.20%`) | `0 / 35` (`≈ 8.20%`) | *Not measured* |
| Negative-task mean token delta vs `bare` | `+16` tokens | `+24` tokens | *Not measured* |
| Cited utilization | `96%` | `96%` | *Not measured* |
| Mean active task time (`KeepNeuro` vs `native`) | `9.82 s` vs `9.45 s` | `11.96 s` vs `12.24 s` | *Not measured* |

---

## 4. Local Compiled-Binary Acceptance Suite (9-Test Tier-1 Suite)

KeepNeuro ships a deterministic **9-test** compiled-binary Tier-1 acceptance suite ([tests/tier1/](../tests/tier1/)) that anyone can run locally:

```sh
CGO_ENABLED=0 go test -count=1 -p 1 -v ./tests/tier1/...
```

What the 9-test Tier-1 suite verifies:
- **Init & retrieval checks (`TestTier1_InitAndPositiveRecall`):** 27 compiled-binary integration checks including 19 direct positive recall cases across code, Markdown, config, DOCX, and PDF fixtures.
- **Negative abstention (`TestTier1_300IndependentNegativePrompts`):** 300 direct negative/chitchat/mechanical prompts + 15 end-to-end compiled-hook negative spot checks + 15 positive calibration queries.
- **Token budgets, staleness, `kn check` precision & privacy/symlink confinement:** Token budget & session dedup (`10/10`), staleness/delete/rename/ignore (`8/8`), 5-rule `kn check` (`100%` precision: `TP=10, FP=0, TN=8, FN=0`), and privacy/secret/symlink leak guards (`10/10`).
- **Fresh-process hook latency (`TestTier1_ColdHookLatencyGate` + `TestTier1_V260_ProjectModeColdHookLatencyGate`):** Measures fresh OS processes **after OS page-cache warmup** in BOTH `external` mode and default `.brain/.local/` `project` mode (`25` MISS, `25` HIT, `25` PostToolUse, `25` parent-walk HIT, `50` combined = `25` HIT + `25` MISS). Local native runs enforce `<= 75 ms` p95 and `<= 250 ms` max; shared `CI` runners enforce `<= 250 ms` max and log measured `p95`.
- **Enterprise scale (`TestTier1_EnterpriseScaleAndBM25F`):** 2,000-file polyglot repository by default (`10,000` files with `KEEPNEURO_SCALE_TEST=1`), measuring full `init+sync`, incremental sync, contentless BM25F `index.sqlite3` size, and `20` HIT + `20` MISS fresh-process hook latency (scale timing thresholds are skipped on shared `CI` runners while correctness assertions always run).

*Re-run `CGO_ENABLED=0 go test -count=1 -p 1 -v ./tests/tier1/...` on your own machine to inspect live timings.*
