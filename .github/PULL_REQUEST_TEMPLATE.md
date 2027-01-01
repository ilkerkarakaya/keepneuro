## Summary

<!-- Explain what changed and why in 2-4 concise bullets. -->

## Invariants Checklist

- [ ] Static pure-Go build stays green (`CGO_ENABLED=0`) with zero new runtime dependencies.
- [ ] No network use outside `internal/release` and zero raw prompts/secrets in telemetry or logs.
- [ ] Fail-closed privacy/freshness/ignore/symlink invariants preserved.
- [ ] Documentation (`README.md`, `docs/`, `CHANGELOG.md`) updated if defaults, flags, or contracts changed.
- [ ] No personal paths, local benchmark dumps, or real credentials included.

## Verification

Paste the commands run locally and their results:

- [ ] `CGO_ENABLED=0 go vet ./...`
- [ ] `CGO_ENABLED=0 go test -count=1 ./cmd/... ./internal/... ./scripts/...`
- [ ] `CGO_ENABLED=0 go test -count=1 -p 1 -v ./tests/tier1/...`
- [ ] `go test -race -count=1 ./...` *(Linux/macOS or CGO-enabled Windows)*
