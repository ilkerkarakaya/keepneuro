# Contributing to KeepNeuro

KeepNeuro is designed around four strict engineering invariants:

1. **Zero external runtime dependencies:** Single static Go binary (`CGO_ENABLED=0`). Never add CGO, Python/Node runtimes, or embedded ML weights.
2. **Zero-token startup & zero noise:** Never dump context at `SessionStart`. All hook changes must preserve `0/300` Tier-1 false injections and `<= 75 ms` cold hook p95 latency.
3. **Fail-closed security, fail-open hooks:** Untrusted repos emit zero bytes. Hook timeouts/lock contention fail open silently within 250 ms without blocking the host AI CLI.
4. **Honest verification:** Every behavioral change needs deterministic Go tests (`go vet ./...`, `go test ./...`, and `./tests/tier1/...`).

## Local Development

```bash
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./cmd/... ./internal/... ./scripts/...
CGO_ENABLED=0 go test -count=1 -p 1 -v ./tests/tier1/...
CGO_ENABLED=0 go test -count=1 ./tests/upgrade/...   # needs the release tags: git fetch --tags
```

On Linux/macOS (or Windows with CGO/gcc enabled), also run:

```bash
go test -race -count=1 ./cmd/... ./internal/... ./scripts/...
go test -race -count=1 -p 1 -v ./tests/tier1/...
```

For the VS Code extension, run `npm test` in `editors/vscode`. `npm run test:vscode` runs it inside an installed VS Code with its own profile. Set `VSCODE_BIN` and `KN_BIN` to the full paths of the two programs first.

## Pull Request Checklist

- Keep changes minimal and scoped; remove dead code rather than layering flags.
- Update `README.md` / `docs/` whenever defaults, flags, or schemas change.
- Never commit personal paths, local benchmark runs, or test credentials.
