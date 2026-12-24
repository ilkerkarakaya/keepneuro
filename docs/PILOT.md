# Testing the KeepNeuro 2.7 development branch

Use a disposable, trusted Git copy in an isolated shell. Keep all production checkouts and global installations unchanged. Start with manual retrieval. Evaluate ingest in a second copy at the same commit so that generated pages cannot influence the baseline.

## Before starting

- Pick a copy with no KeepNeuro state, existing memory, project hooks or sensitive data. Keep agent plugins and global hooks out of this test session. `--harness none` prevents new registrations. It cannot turn off earlier registrations.
- Write down five questions with known first source paths and two unrelated questions before running any queries. Use the same questions and expected paths in both copies. Keep the answers and notes outside the indexed folders.
- Use the development binary by its full path. A normal build without the version override still reports the last released version. From the KeepNeuro checkout, PowerShell users with Go installed can build the candidate as follows.

```powershell
$env:CGO_ENABLED = '0'
$kn = Join-Path $PWD 'dist/kn-v2.7.0-dev.3-windows-amd64.exe'
go build -buildvcs=false -trimpath -ldflags="-s -w -X github.com/ilkerkarakaya/keepneuro/internal/schema.AppVersion=2.7.0-dev.3" -o $kn ./cmd/kn
if ($LASTEXITCODE -ne 0) { throw 'Build failed' }
& $kn version
```

## First pass with manual retrieval

Set `$copy` to the absolute path of the disposable copy. Run one command at a time and stop on an error.

```powershell
$env:KEEPNEURO_AUTONOMY = 'manual'
& $kn init --root $copy --harness none --local --json
& $kn status --root $copy --json
& $kn sync --root $copy
& $kn recall 'ReplaceWithKnownSymbol' --root $copy --strict --json
```

Check the root, binary, state mode, trust and health. Stop if unexpected hooks, wiki pages or memory entries appear. `--local` changes Git visibility. Tracked files stay visible. Manual mode still allows explicit writes.

For each known question, confirm that the first hit has the expected path, `verified` is true and its cited lines support the answer. For each unrelated question expect zero hits. After changing an example file, repeat the query before sync to check that old text disappears. Then sync and check the updated lines. Repeat with an ignored file.

## Second pass with reviewed ingest

Initialize the second copy the same way. Check `kn ingest --schema` for `apply_schema_version` 3. Start with one non-sensitive document. Review the prepared evidence, the proposed page, and all target paths before applying. Follow the [ingest guide](INGEST.md) for payloads, conflicts and recovery. Keep payloads outside the repository. Do not automate replacement of user edits.

Repeat the seven questions. Record any newly correct or newly wrong first paths and the cost of preparation and sync. Do not enable autonomous capture based on a small sample.

## What to record

| Observation | Manual | With reviewed ingest |
|---|---|---|
| Candidate version, platform, commit and state mode | | |
| Verified first paths out of five | | |
| Unrelated queries with results out of two | | |
| Stale or ignored content returned | | |
| Init, sync and retrieval times | | |
| Warnings, unconfirmed events and unexpected writes | | |

Share only the summary and redacted reproduction steps. Keep raw prompts, source excerpts, paths and database files private. A clean pilot is one input to the release decision. Fresh-process latency, event delivery under load, and live harness integration require separate validation.
