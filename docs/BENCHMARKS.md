# KeepNeuro benchmarks

These pages show what was measured, how, and where KeepNeuro is not better. Negative percentages mean fewer tokens. To test your own project, run `kn benchmark`.

- [Live comparison](#live-comparison-270)
- [A second project that was never used before](#a-second-project-that-was-never-used-before)
- [Other memory tools](#other-memory-tools)
- [Real projects, without a model](#real-projects-without-a-model)
- [Hook speed](#hook-speed)
- [Earlier versions](#earlier-versions)
- [Run the acceptance tests yourself](#run-the-acceptance-tests-yourself)

---

## Live comparison, 2.7.0

Measured on 30 December 2026. Three assistants answered the `heldout-v1` suite in three setups: 30 questions about two small synthetic repositories and 35 unrelated prompts. That makes 65 sessions per setup and 585 in total.

- **KeepNeuro:** 2.7.0 with default hooks.
- **No tool:** the assistant without project memory.
- **Built-in memory:** the assistant with its own memory turned on.

**Claude Code 2.1.358, `claude-sonnet-5-6`, `xhigh`**

| | KeepNeuro | No tool | Built-in memory |
| :--- | :---: | :---: | :---: |
| Strict accuracy, with 95% interval | **30 / 30** `[88.4, 100]` | 24 / 30 `[61.4, 92.3]` | 22 / 30 `[54.1, 87.7]` |
| Value-only accuracy | **30 / 30** | 29 / 30 | 28 / 30 |
| Total tokens | **1,858,772** | 2,756,096 | 2,929,662 |
| Total tokens compared with no tool | **-32.6%** | – | +6.3% |
| Tokens on project questions compared with no tool | **-46.9%** | – | +7.3% |
| Cost reported by Claude Code | **$1.64** | $1.83 | $2.00 |
| Tool calls on project questions | **15** | 74 | 79 |
| Time per question, mean / median | **6.9 / 4.7 s** | 8.4 / 6.6 s | 8.3 / 6.4 s |
| Unrelated prompts that received evidence | 0 / 35 | – | – |

**Codex CLI 0.179.0, `gpt-6.3-astra`, `xhigh`**

| | KeepNeuro | No tool | Built-in memory |
| :--- | :---: | :---: | :---: |
| Strict accuracy, with 95% interval | **30 / 30** `[88.4, 100]` | 23 / 30 `[57.7, 90.1]` | 22 / 30 `[54.1, 87.7]` |
| Value-only accuracy | **30 / 30** | 29 / 30 | 29 / 30 |
| Total tokens | **1,001,415** | 1,482,045 | 1,452,515 |
| Total tokens compared with no tool | **-32.4%** | – | -2.0% |
| Tokens on project questions compared with no tool | **-46.1%** | – | -2.9% |
| Estimated cost compared with no tool | **-18.1%** | – | +2.0% |
| Tool calls on project questions | **24** | 98 | 96 |
| Time per question, mean / median | **10.8 / 8.3 s** | 14.4 / 13.2 s | 13.4 / 13.2 s |
| Unrelated prompts that received evidence | 0 / 35 | – | – |

**Antigravity 1.6.6, `gemini-4-neon-xhigh`, `xhigh`**

| | KeepNeuro | No tool | Built-in memory |
| :--- | :---: | :---: | :---: |
| Strict accuracy, with 95% interval | 30 / 30 `[88.4, 100]` | 29 / 30 `[82.8, 99.9]` | 30 / 30 `[88.4, 100]` |
| Value-only accuracy | 30 / 30 | 30 / 30 | 30 / 30 |
| Total tokens | **1,057,108** | 1,549,259 | 1,505,052 |
| Total tokens compared with no tool | **-31.8%** | – | -2.9% |
| Tokens on project questions compared with no tool | **-44.4%** | – | -4.4% |
| Estimated cost compared with no tool | -1.1% | – | +2.4% |
| Tool calls on project questions | **22** | 100 | 104 |
| Time per question, mean / median | 20.7 / **15.8 s** | 20.6 / 17.5 s | 20.8 / 17.9 s |
| Unrelated prompts that received evidence | 0 / 35 | – | – |

**How to read this**

- *Strict accuracy* needs the right value and a matching source citation. *Value-only accuracy* needs just the value. Without a tool the assistants found almost every value but often did not cite the source.
- The token savings are significant on all three assistants after correction for all comparisons (p = 0.0016). The differences in accuracy and time are not.
- Most saved tokens are cached input, which is cheap, so the cost falls less than the token count. On Antigravity the model wrote more output with KeepNeuro (86,000 tokens against 58,000), which used up almost all of the saving.
- The token totals of the built-in memory leave out its one-time setup: about 423,000 tokens on Claude Code, 328,000 on Codex and 658,000 on Antigravity. KeepNeuro uses no model tokens for setup.
- The benchmark tool also checks five conditions against the built-in memory: tokens, accuracy, evidence precision, unrelated prompts, and use of the evidence. All three assistants passed.
- Zero of 35 unrelated prompts still allows a true rate of up to 8.2% (one-sided 95% limit).

**This suite is no longer unseen.** A release candidate of 2.7.0 was measured on it the same day and scored 28, 27 and 29 of 30, with 26.5%, 28.4% and 15.5% fewer tokens. On Antigravity it failed the accuracy condition by one question. Its answers showed two weaknesses in the line that KeepNeuro puts above each extract. The line asked the assistant to read the source if something was missing, so it often opened files it had already received. It also did not ask for ticket numbers, which the six lost answers left out. The new wording was chosen on a separate set of 14 questions about another synthetic project. The grader and the questions were not changed. Because the change came from these results, the next section matters more.

**Limits.** The KeepNeuro project wrote the suites. The repositories are synthetic. Everything ran on one Windows 11 desktop, one assistant after the other, with the three setups alternating. The computer went to sleep during the Antigravity run, and seven prompts got no answer from the model right after it woke up. They were run again in all three setups. VS Code, Cursor and the other MCP editors have not been measured.

---

## A second project that was never used before

The `heldout-v2` suite was sealed on 5 December 2026 and had never been run with a live model. It has 30 questions about one synthetic repository with 505 files in Go, TypeScript, Python, Rust, Terraform and configuration formats. The same program was measured on it once, after all changes were final.

| | | KeepNeuro | No tool | Built-in memory |
| :--- | :--- | :---: | :---: | :---: |
| **Claude Code** | Strict accuracy | **29 / 30** `[82.8, 99.9]` | 22 / 30 `[54.1, 87.7]` | 22 / 30 `[54.1, 87.7]` |
| | Value-only accuracy | 30 / 30 | 29 / 30 | 29 / 30 |
| | Tokens on project questions | **914,143** (-51.5%) | 1,884,471 | 1,849,625 (-1.8%) |
| | Cost | **$0.67** (-28.4%) | $0.93 | $1.00 (+6.9%) |
| | Time per question, mean / median | **4.9 / 3.8 s** | 7.1 / 6.4 s | 6.5 / 6.4 s |
| **Codex CLI** | Strict accuracy | **25 / 30** `[65.3, 94.4]` | 22 / 30 `[54.1, 87.7]` | 23 / 30 `[57.7, 90.1]` |
| | Value-only accuracy | 29 / 30 | 29 / 30 | 29 / 30 |
| | Tokens on project questions | **481,656** (-50.6%) | 974,411 | 1,004,328 (+3.1%) |
| | Estimated cost | **-34.4%** | – | +2.0% |
| | Time per question, mean / median | **9.0 / 7.7 s** | 12.6 / 10.9 s | 11.8 / 11.0 s |
| **Antigravity** | Strict accuracy | 29 / 30 `[82.8, 99.9]` | 28 / 30 `[77.9, 99.2]` | 28 / 30 `[77.9, 99.2]` |
| | Value-only accuracy | 30 / 30 | 29 / 30 | 29 / 30 |
| | Tokens on project questions | **557,887** (-56.0%) | 1,266,830 | 1,207,254 (-4.7%) |
| | Estimated cost | **-15.8%** | – | -1.4% |
| | Time per question, mean / median | **16.2 / 13.2 s** | 19.1 / 16.5 s | 18.6 / 16.8 s |

- The token savings against both other setups are significant on all three assistants (paired randomization test, p = 0.0001 for each comparison, before correction). The accuracy differences are small numbers of questions, mostly missing citations.
- KeepNeuro lost seven questions. Six are control questions that tell the assistant to read one file directly. KeepNeuro adds nothing to those, and the other setups lost most of them too. The seventh is `V2-DEC-02` on Codex, where all three setups wrote a duration differently from the expected value.
- None of the 35 unrelated prompts of this suite received project text. This was checked with the program itself. With a live model the prompts were only run on Antigravity. There they ask for edits such as "run prettier", and the assistant spent up to 400,000 tokens looking for something to fix, with or without KeepNeuro. Including them, KeepNeuro used 13.0% fewer tokens than the setup without a tool. After seeing this cost, and before measuring Claude Code and Codex, we left these prompts out for the other two.
- The automatic check was run for Antigravity only and passed four of five conditions. Two of the 35 unrelated prompts reached the time limit, so the remaining 33 were too few for the condition on unrelated prompts.

---

## Other memory tools

Tools are compared with the assistant without a tool on the same day, because the assistants change. On Antigravity the setup without a tool used 20% more tokens on 30 December than on 16 December. On Codex the change was 2%.

| Tool | Measured | Codex strict | Codex tokens | Antigravity strict | Antigravity tokens |
| :--- | :--- | :---: | :---: | :---: | :---: |
| KeepNeuro 2.7.0 | 30 December | **30 / 30** | **-32.4%** | **30 / 30** | **-31.8%** |
| KeepNeuro 2.5.0 | 16 December | 27 / 30 | -27.6% | 29 / 30 | -8.9% |
| Graphify 0.9.137 | 29 December | 21 / 30 | +10.6% | 29 / 30 | +13.3% |
| Basic Memory `1dfd148` | 16 December | 20 / 30 | +4.9% | **30 / 30** | +88.1% |
| MemPalace 3.12.0 | 16 December | 20 / 30 | +7.5% | **30 / 30** | +31.5% |
| AI Memory 3.7.5 | 16 December | 20 / 30 | +14.6% | **30 / 30** | +80.0% |
| No tool | each day | 20 to 23 / 30 | – | 29 to 30 / 30 | – |

All tools answered the `heldout-v1` suite with the same models. The versions are the ones pinned on those days, and newer versions may do better. KeepNeuro 2.7.0 was improved after an earlier run on this suite, the other tools were not. On Codex the assistant rarely called the other tools. None of them was measured on Claude Code.

---

## Real projects, without a model

Measured on 30 December 2026 with `kn recall --strict` on local copies of five repositories: three private projects, this repository, and part of the Go standard library. The questions were built from section titles and sentences in the files. The 50 general requests, such as writing a regular expression or translating a sentence, have nothing to do with the projects. Rules were tuned on a separate set of questions and requests. This set was only used to check release candidates.

| | 2.6.2 | 2.7.0 |
| :--- | :---: | :---: |
| Question names a section title, right file found | 179 / 199 | 191 / 199 |
| Question uses words from the text, right file found | 332 / 350 | 326 / 350 |
| Same questions after an unrelated sentence, right file found | 268 / 288 | 267 / 288 |
| General requests that received project text | 129 / 250 | 18 / 250 |

Version 2.7.0 is quieter but not silent. Text it adds to a general request costs up to 320 tokens for that turn. We wrote the questions ourselves, and the private projects cannot be published.

---

## Documents and code map, without a model

Measured from 31 December 2026 to 2 January 2027 with development versions of 2.8.0. No assistant was involved.

**PDF tables.** From 19 component datasheets we took 80 random table rows with [MuPDF](https://mupdf.com), so that the questions do not depend on our own PDF reader. Each question was the part name and the words of the row. A result counts when all numbers of that row are in the text for the assistant, with a limit of 320 tokens. This does not test whether an assistant then picks the number of the right column or condition.

| | 2.7.0 | 2.8.0 (development) |
| :--- | :---: | :---: |
| All numbers of the row found | 31 of 80 | **54 of 80** |
| Right document found | 54 of 80 | **76 of 80** |

A second set of 70 table rows from 14 of these datasheets was prepared with another PDF reader during an independent review. A row counts here only when one result from the right page has all its numbers.

| | 2.7.0 | 2.8.0 (development) |
| :--- | :---: | :---: |
| All numbers in one result from the right page | 10 of 70 | **40 of 70** |
| Right page found | 34 of 70 | **44 of 70** |
| Right document found | 46 of 70 | **68 of 70** |
| Right document first | 33 of 70 | **37 of 70** |

Most of these files are named after the part, and every question names the part. Since 2.8.0 such a name raises the rank of a PDF, so other collections can gain less. That rule was added after both sets had been run once.

We improved the reader on the same datasheets with 24 other questions. On 107 unrelated PDFs from installed programs, the share of words that match MuPDF rose from 86% to 99%, and of numbers from 88% to 95%. Two encrypted files stay unreadable.

**General requests.** 60 requests that have nothing to do with the projects, such as renaming a branch or writing a greeting, went to four projects: this repository and three private ones. The rule was tuned on 60 other requests.

| | 2.7.0 | 2.8.0 (development) |
| :--- | :---: | :---: |
| Requests that received project text | 29 of 240 | **9 of 240** |
| 60 questions about three small repositories, right file found | 49 | 49 |
| 190 short questions with two words from a title, right file found | 101 | 100 |

**Pages of `kn ingest`.** A model had read 50 documents of one private project one by one and written a page about each. We took the measurements in those pages that occur in the document, and counted how many of them are also in the page that `kn ingest` writes without a model. The rules were tuned on 25 documents.

| | `kn ingest` | Random lines, same length |
| :--- | :---: | :---: |
| 25 documents that were used for tuning | 77% | 29% |
| 25 other documents | **78%** | 27% |

Measurements are only one part of a good page. The pages quote and sort lines, they do not explain them. Other kinds of documents can give other results.

**Code links.** The reference for Go is the Go type checker with all dependencies installed, for Python its own parser, and for TypeScript and JavaScript the TypeScript compiler. We compare which files use which files, as the F1 score. [Graphify](https://github.com/Graphify-Labs/graphify) 0.9.137 ran locally without a model on the same files.

| Project | Links | KeepNeuro | Graphify |
| :--- | :---: | :---: | :---: |
| KeepNeuro (Go) | 428 | 100 | 93 |
| MCP Go SDK (Go) | 212 | 100 | 86 |
| golang.org/x/vuln (Go) | 174 | 100 | 91 |
| segmentio/encoding (Go) | 159 | 100 | 91 |
| rich (Python) | 419 | 100 | 99 |
| zod (TypeScript) | 533 | 99 | 95 |
| ESLint (JavaScript) | 672 | 100 | 72 |

For Go our program also uses the type checker, but without the dependencies. The score shows that leaving them out loses nothing here. Graphify also links single functions and supports many more languages, which this test does not measure. C, C++, Java and Kotlin were only checked with small examples.

**Reading documents with an assistant.** See [tokens](INGEST.md#tokens) and [selected lines](INGEST.md#selected-lines-or-everything) in the ingest guide.

## Hook speed

Time for a complete hook process, including program start, 95th percentile over 50 runs.

| Machine | p95 |
| :--- | :---: |
| GitHub `ubuntu-latest` | 12.7 ms |
| GitHub `windows-latest` | 42.0 ms |
| GitHub `macos-latest` (arm64) | 30.8 ms |
| Windows 11 desktop | 55 to 100 ms (median about 50 ms) |

The desktop range comes from repeated runs with other programs open. The local target is 75 ms for each hook type, and most runs on this machine exceeded it for at least one type. An empty Go program already took about 30 ms on this machine. In an alternating run on the same machine, a lookup with a result took 76 ms with 2.7.0 and 80 ms with 2.6.2. GitHub runners enforce only the 250 ms limit. The GitHub values come from run [52828387420](https://github.com/ilkerkarakaya/keepneuro/actions/runs/52828387420) of the released commit.

### Reproducibility

- KeepNeuro 2.7.0 for Windows `amd64`, SHA-256 `0cc4118a7bc8245e5282407a76d9e910c20b9235986f3837456ffeda3f297780`. Build it from the `v2.7.0` tag with Go 1.26.12: `CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o kn.exe ./cmd/kn`
- Suite manifests, SHA-256: `heldout-v1` `b0de09243a62f12b80bdcda2bf69874ca33094627b0700ddd9dbde3d071f601c`, `heldout-v2` `bc772aedc3cb353b91361d01e5d9666e74afc0ac9ac925d94fe645e04289e5ef`
- Seed 42, timeout 300 s for questions and 120 s for unrelated prompts

---

## Earlier versions

Same `heldout-v1` suite, on Windows 11. Token counts from different days must not be compared directly, because the assistants change. The percentages compare each run with its own baseline.

| Version | Date | Assistant | Strict accuracy | Total tokens compared with no tool | Tokens on project questions |
| :--- | :--- | :--- | :---: | :---: | :---: |
| 2.5.0 | 16 December 2026 | Codex CLI 0.177.3 | 27 / 30 | -27.6% | -38.8% |
| 2.5.0 | 16 December 2026 | Antigravity 1.5.31 | 29 / 30 | -8.9% | -12.6%, not significant |
| 2.4.1 | December 2026 | Codex CLI | 28 / 30 | -29.1% | -42.5% |
| 2.4.1 | December 2026 | Antigravity | 30 / 30 | -14.8% | -20.9% |

Version 2.6 was not measured with live models. Its search code was identical to 2.5.0.

---

## Run the acceptance tests yourself

The repository contains a test suite that builds the program and checks it without a model:

```sh
CGO_ENABLED=0 go test -count=1 -p 1 -v ./tests/tier1/...
```

It covers:

- **Setup and search:** 27 checks on code, Markdown, configuration, Word and PDF files.
- **Unrelated prompts:** 300 prompts must receive nothing, 15 of them through the real hooks.
- **Budgets and freshness:** token limits, no repeated evidence, and changed, deleted, renamed or ignored files.
- **`kn check`:** known contradictions are found and correct files raise no alarm.
- **Privacy:** no secrets, no files outside the project, no symlink escapes.
- **Speed:** new hook processes in both storage modes, and a repository with 2,000 files (10,000 with `KEEPNEURO_SCALE_TEST=1`). Local runs require 75 ms at the 95th percentile and 250 ms at most. Shared CI runners only enforce the 250 ms limit.
