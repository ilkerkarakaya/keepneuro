package tier1_test

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// writeProjectSources populates root with 100% synthetic multi-language source files,
// configs, and pure-Go PDF & DOCX specs (zero brain/ files so `kn init` runs cleanly first).
func writeProjectSources(t *testing.T, root string) {
	t.Helper()

	writeText := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	writeBytes := func(rel string, data []byte) {
		t.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Go sources
	writeText("internal/ledger/engine.go", `package ledger

import (
	"errors"
	"os"
)

const LedgerBatchLimit = 250

var ErrLedgerLock = errors.New("ERR_LEDGER_LOCK_42")

// CommitLedgerBatch persists journal entries under WAL synchronous=NORMAL.
func CommitLedgerBatch(entries []string) (int, error) {
	if os.Getenv("LEDGER_WAL_MODE") == "" {
		return 0, ErrLedgerLock
	}
	return len(entries), nil
}

// ComputeEpochChecksum returns a deterministic ledger epoch digest.
func ComputeEpochChecksum(epoch int) string {
	if epoch <= 0 {
		return "epoch-zero"
	}
	return "epoch-ok"
}
`)

	writeText("internal/payment/gateway.go", `package payment

import (
	"errors"
	"os"
)

var ErrVaultMismatch = errors.New("ErrVaultMismatch: vault fingerprint diverged")

// AuthorizeSettlement validates idempotency key and vault digest.
func AuthorizeSettlement(idemKey string) error {
	if os.Getenv("PAYMENT_VAULT_REGION") == "" {
		return ErrVaultMismatch
	}
	if idemKey == "" {
		return errors.New("empty idempotency key")
	}
	return nil
}
`)

	writeText("internal/thermal/controller.go", `package thermal

const EmergencyCutoffCelsius = 85

// EvaluateInterlock trips cooling actuators above EmergencyCutoffCelsius.
func EvaluateInterlock(tempC int) bool {
	return tempC >= EmergencyCutoffCelsius
}
`)

	// TypeScript source
	writeText("web/payment-gw/reconciler.ts", `export interface SettlementLine {
  idempotencyKey: string;
  minorUnits: number;
}

export function ReconcileSettlement(lines: SettlementLine[]): number {
  let total = 0;
  for (const item of lines) {
    total += item.minorUnits;
  }
  return total;
}
`)

	// Python source
	writeText("services/thermal-ctrl/regulator.py", `"""Thermal chamber PID supervision for thermal-ctrl."""

EMERGENCY_CUTOFF_C = 85


def regulate_chamber_temp(measured_c: float, setpoint_c: float) -> float:
    if measured_c >= EMERGENCY_CUTOFF_C:
        return 0.0
    return max(0.0, setpoint_c - measured_c)
`)

	// PowerShell source
	writeText("scripts/deploy-ledger.ps1", `param(
    [string]$Environment = "staging"
)

function Invoke-LedgerDeploy {
    param([string]$TargetEnv)
    Write-Output "Deploying ledger-svc to $TargetEnv"
}

Invoke-LedgerDeploy -TargetEnv $Environment
`)

	// Structured configs (.env.example, YAML, JSON)
	writeText(".env.example", `LEDGER_WAL_MODE=wal_normal
PAYMENT_VAULT_REGION=eu-central-1
`)

	writeText("config/prod.yaml", `ledger:
  busy_timeout: 5000 ms
payment:
  idempotency_window: 24 h
thermal:
  cutoff: 85 C
`)

	writeText("config/test.yaml", `ledger:
  busy_timeout: 500 ms
payment:
  idempotency_window: 1 h
`)

	writeText("config/service.json", `{
  "service": "ledger-svc",
  "protocol": "grpc",
  "max_streams": 128
}
`)

	// Plain documentation
	writeText("docs/architecture.md", `# Ledger, Payment, and Thermal Topology

The platform consists of three independent services:

- **ledger-svc**: append-only double-entry journal written in Go.
- **payment-gw**: settlement gateway and TypeScript reconciler.
- **thermal-ctrl**: chamber thermal interlock controller in Go and Python.
`)

	// Pure-Go synthetic DOCX spec
	writeBytes("specs/capacity.docx", buildSyntheticCapacityDOCX(t))

	// Pure-Go synthetic 2-page PDF spec
	writeBytes("specs/system-spec.pdf", buildSyntheticSystemSpecPDF())
}

// writeProjectBrain populates .brain/memory/ and .brain/wiki/ records after `kn init`.
func writeProjectBrain(t *testing.T, root string) {
	t.Helper()

	writeText := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	fileSHA := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s for sha: %v", rel, err)
		}
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}

	// Memory: Decisions (EN + TR + Superseded) with real SHA-256 evidence hashes
	writeText(".brain/memory/decisions/ledger-wal.md", `---
id: dec-ledger-wal
kind: decision
status: active
scope: prod
confidence: HIGH
title: Ledger SQLite WAL Synchronous Mode Decision
tags: [ledger-svc, sqlite, wal, busy_timeout]
evidence:
  - path: internal/ledger/engine.go
evidence_hashes:
  internal/ledger/engine.go: `+fileSHA("internal/ledger/engine.go")+`
---
# Ledger SQLite WAL Synchronous Mode Decision

`+"`ledger-svc`"+` mandates SQLite WAL journal mode with `+"`synchronous=NORMAL`"+` and `+"`busy_timeout=5000ms`"+` in production.
Batch commits through `+"`ledger.CommitLedgerBatch`"+` avoid full fsync stalls while preserving crash durability across checkpoints.
`)

	writeText(".brain/memory/decisions/odeme-temizlik.md", `---
id: dec-odeme-temizlik
kind: decision
status: active
scope: prod
confidence: HIGH
title: Ödeme Kuyruğu ve Önbellek Temizlik Kararı
tags: [odeme, temizlik, karar, sorgu, onbellek]
evidence:
  - path: internal/payment/gateway.go
evidence_hashes:
  internal/payment/gateway.go: `+fileSHA("internal/payment/gateway.go")+`
---
# Ödeme Kuyruğu ve Önbellek Temizlik Kararı

Ödeme ağ geçidinde her gece saat 03:00 UTC'de otomatik önbellek temizlik döngüsü çalıştırılması karar altına alındı.
Bu karar kapsamında her sorgu zaman aşımı 1200ms ile sınırlandırıldı ve yetim kalan ödeme oturumları temizlik aşamasında arşivlenir.
`)

	writeText(".brain/memory/decisions/payment-idempotency.md", `---
id: dec-payment-idempotency
kind: decision
status: active
scope: prod
confidence: HIGH
title: PaymentGateway 24h Idempotency Window
tags: [payment-gw, idempotency, settlement]
evidence:
  - path: internal/payment/gateway.go
  - path: web/payment-gw/reconciler.ts
evidence_hashes:
  internal/payment/gateway.go: `+fileSHA("internal/payment/gateway.go")+`
  web/payment-gw/reconciler.ts: `+fileSHA("web/payment-gw/reconciler.ts")+`
---
# PaymentGateway 24h Idempotency Window

`+"`payment-gw`"+` retains settlement idempotency keys for exactly 24 hours in `+"`payment.AuthorizeSettlement`"+`.
Downstream batch verification uses `+"`reconciler.ReconcileSettlement`"+` to detect duplicate minor-unit postings before ledger finalization.
`)

	writeText(".brain/memory/decisions/thermal-interlock.md", `---
id: dec-thermal-interlock
kind: decision
status: active
scope: prod
confidence: HIGH
title: ThermalRegulator 85C Emergency Cutoff Policy
tags: [thermal-ctrl, interlock, safety]
evidence:
  - path: internal/thermal/controller.go
  - path: services/thermal-ctrl/regulator.py
evidence_hashes:
  internal/thermal/controller.go: `+fileSHA("internal/thermal/controller.go")+`
  services/thermal-ctrl/regulator.py: `+fileSHA("services/thermal-ctrl/regulator.py")+`
---
# ThermalRegulator 85C Emergency Cutoff Policy

Both `+"`thermal.EvaluateInterlock`"+` and `+"`regulator.regulate_chamber_temp`"+` enforce a hard 85 C emergency interlock cutoff.
Heater power must drop to zero immediately when chamber telemetry reaches or exceeds 85 C.
`)

	writeText(".brain/memory/decisions/old-sync-mode.md", `---
id: dec-ledger-wal-old
kind: decision
status: superseded
superseded_by: dec-ledger-wal
scope: prod
confidence: MEDIUM
title: Legacy Rollback Journal Mode for Ledger
tags: [ledger-svc, legacy, rollback-journal]
---
# Legacy Rollback Journal Mode for Ledger

Historical note: ledger-svc previously used SQLite DELETE rollback journal with synchronous=FULL before migrating to WAL mode.
`)

	// Memory: Solved bugs
	writeText(".brain/memory/solved/ledger-lock-42.md", `---
id: solved-ledger-lock-42
kind: solved
status: active
confidence: HIGH
title: Resolved ERR_LEDGER_LOCK_42 on Concurrent Batch Commit
error_signatures:
  - ERR_LEDGER_LOCK_42
fix_ref:
  - internal/ledger/engine.go
evidence_hashes:
  internal/ledger/engine.go: `+fileSHA("internal/ledger/engine.go")+`
---
# Resolved ERR_LEDGER_LOCK_42 on Concurrent Batch Commit

Root cause: `+"`ERR_LEDGER_LOCK_42`"+` fired in `+"`ledger.CommitLedgerBatch`"+` when concurrent writers lacked `+"`LEDGER_WAL_MODE`"+` and `+"`busy_timeout=5000ms`"+`.
Fix: serialize batch transaction begin via `+"`BEGIN IMMEDIATE`"+` and require `+"`LEDGER_WAL_MODE=wal_normal`"+` in `+"`internal/ledger/engine.go`"+`.
`)

	writeText(".brain/memory/solved/vault-mismatch.md", `---
id: solved-vault-mismatch
kind: solved
status: active
confidence: HIGH
title: Resolved ErrVaultMismatch During Regional Failover
error_signatures:
  - ErrVaultMismatch
fix_ref:
  - internal/payment/gateway.go
evidence_hashes:
  internal/payment/gateway.go: `+fileSHA("internal/payment/gateway.go")+`
---
# Resolved ErrVaultMismatch During Regional Failover

Root cause: `+"`ErrVaultMismatch`"+` occurred in `+"`payment.AuthorizeSettlement`"+` whenever `+"`PAYMENT_VAULT_REGION`"+` was unset or drifted from the vault KMS key alias.
Fix: bind `+"`PAYMENT_VAULT_REGION`"+` explicitly at startup and reject unsigned settlement envelopes in `+"`internal/payment/gateway.go`"+`.
`)

	// Memory: Rules
	writeText(".brain/memory/rules.md", `# Project Engineering Rules

<!-- kn-rule:start {"id":"rule-ledger-wal","status":"active","scope":"prod"} -->
Never disable WAL synchronous=NORMAL on ledger-svc production shards without an approved migration ADR.
<!-- kn-rule:end -->
`)

	// Wiki with verified anchor
	writeText(".brain/wiki/overview.md", `# Platform Wiki Overview

Ledger batch commits enter through `+"`CommitLedgerBatch`"+` ^[verified:internal/ledger/engine.go:L12-L18].
Thermal interlock thresholds are enforced by `+"`EvaluateInterlock`"+` ^[verified:internal/thermal/controller.go:L5-L8].
`)
}

// buildSyntheticCapacityDOCX constructs a pure-Go DOCX archive with headings,
// Turkish characters, and a capacity budget table.
func buildSyntheticCapacityDOCX(t *testing.T) []byte {
	t.Helper()
	docXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading1"/></w:pPr>
      <w:r><w:t>Kapasite Planlama Özeti</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>LedgerEngine ve PaymentGateway servisleri için üretim kaynak kotaları aşağıdadır.</w:t></w:r>
    </w:p>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading2"/></w:pPr>
      <w:r><w:t>Üretim Kaynak Tablosu</w:t></w:r>
    </w:p>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Component</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>MemoryCap</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>TargetLatency</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Scope</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>LedgerEngine</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>512 MiB</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>250 ms</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>prod</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>ThermalSupervisor</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>128 MiB</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>40 ms</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>prod</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
  </w:body>
</w:document>`

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range map[string][]byte{
		"[Content_Types].xml": []byte(`<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/></Types>`),
		"word/document.xml":   []byte(docXML),
	} {
		fw, err := zw.Create(name)
		if err != nil {
			t.Fatalf("docx zip create %s: %v", name, err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("docx zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("docx zip close: %v", err)
	}
	return buf.Bytes()
}

// buildSyntheticSystemSpecPDF constructs a spec-valid 2-page PDF 1.4 document in pure Go.
func buildSyntheticSystemSpecPDF() []byte {
	flate := func(raw []byte) []byte {
		var b bytes.Buffer
		zw := zlib.NewWriter(&b)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		return b.Bytes()
	}
	streamObj := func(dict string, data []byte) string {
		var b bytes.Buffer
		if dict != "" {
			fmt.Fprintf(&b, "<< %s /Length %d >>\nstream\n", dict, len(data))
		} else {
			fmt.Fprintf(&b, "<< /Length %d >>\nstream\n", len(data))
		}
		b.Write(data)
		b.WriteString("\nendstream")
		return b.String()
	}

	objs := []string{
		`<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>`,
		streamObj(`/Filter /FlateDecode`, flate([]byte("BT /F1 12 Tf 72 720 Td (Page One ThermalCtrl Interlock Spec: PyroGuard sensor polls at 200Hz with 85C hardware latch.) Tj ET"))),
		streamObj(``, []byte("BT /F1 12 Tf 72 720 Td (Page Two PaymentGW Quorum Spec: SettlementVault requires dual HMAC attestation and 24h replay window.) Tj ET")),
		`<< /Type /Page /Parent 6 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 1 0 R >> >> /Contents 2 0 R >>`,
		`<< /Type /Page /Parent 6 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 1 0 R >> >> /Contents 3 0 R >>`,
		`<< /Type /Pages /Kids [4 0 R 5 0 R] /Count 2 >>`,
		`<< /Type /Catalog /Pages 6 0 R >>`,
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 7 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefPos)
	return buf.Bytes()
}

// negativePrompts300 returns 300 genuinely distinct, independent unrelated prompts
// spanning 10 realistic categories (30 prompts each) for statistical false-injection testing.
func negativePrompts300() []string {
	return []string{
		// 1. English greetings & meta chat (30)
		"hello",
		"hi there, ready to start?",
		"good morning!",
		"hey, can we continue from where we stopped?",
		"thanks a lot!",
		"thank you, looks great",
		"okay, sounds good to me",
		"sure, let us proceed",
		"yes please go ahead",
		"no wait, hold on a second",
		"awesome work, appreciated",
		"great, what is next?",
		"all clear now, thanks",
		"cool, moving on",
		"got it, makes sense",
		"perfect, let us wrap up for today",
		"hi, are you ready for another quick task?",
		"nice job on that last change",
		"alright, let us take it step by step",
		"understood, continue please",
		"sounds reasonable, let us do it",
		"yep, that works for me",
		"nope, let us skip that part",
		"hold on, give me a minute",
		"welcome back, let us keep going",
		"good afternoon, quick check-in",
		"good evening, one small favor",
		"cheers, see you tomorrow",
		"noted, thank you very much",
		"fine by me, carry on",

		// 2. Turkish greetings & meta chat (30)
		"merhaba",
		"selam, hazir misin?",
		"günaydın, başlayalım mı?",
		"teşekkürler, çok iyi oldu",
		"sağol, harika görünüyor",
		"tamam, devam edebiliriz",
		"peki, öyle yapalım",
		"evet lütfen devam et",
		"hayır şimdilik bekleyelim",
		"olur, bu şekilde ilerleyelim",
		"anladım, teşekkür ederim",
		"süper, sıradaki adıma geçelim",
		"elinize sağlık, güzel olmuş",
		"iyi akşamlar, kısa bir şey soracağım",
		"kolay gelsin, hazır olduğunda başla",
		"tamamdır, not aldım",
		"oldukça mantıklı görünüyor",
		"şimdilik bu kadar yeterli",
		"bir saniye bekle lütfen",
		"devam et, seni dinliyorum",
		"harika, başka bir şeye gerek yok",
		"gayet temiz oldu, sağolasın",
		"olabilir, bir deneyelim",
		"şimdi biraz mola verelim",
		"hoş bulduk, çalışmaya başlayalım",
		"kabul, bu plan bana uyar",
		"tekrar merhaba, kaldığımız yerden devam",
		"çok teşekkürler, görüşürüz",
		"iyi günler, bir kontrol yapalım",
		"sorun değil, aynen böyle kalsın",

		// 3. Generic refactoring & variable/loop renaming (30)
		"rename this variable from x to count",
		"rename the local variable tmp to buffer",
		"extract this loop into a helper function",
		"invert this if condition for early return",
		"simplify the nested ternary expression here",
		"replace the for loop with a range loop",
		"convert this switch statement to a lookup map",
		"inline this one-line wrapper function",
		"split this long method into two smaller functions",
		"rename the loop index i to rowIdx",
		"swap the order of these two helper functions",
		"remove this dead branch that never executes",
		"collapse duplicate return statements at the end",
		"move this constant to the top of the file",
		"change the parameter name from val to input",
		"unroll this trivial two-iteration loop",
		"use a struct literal instead of field assignments",
		"replace string concatenation with strings.Builder",
		"preallocate the slice capacity before appending",
		"change this pointer receiver to a value receiver",
		"group related constants into a single const block",
		"alphabetize the fields in this struct definition",
		"convert magic numbers in this loop to named constants",
		"replace bare return with explicit return values",
		"flatten the nested else-if chain into early returns",
		"rename the helper parameter dst to target",
		"remove redundant parentheses around the condition",
		"change uint to int for loop counter clarity",
		"use defer to close the file right after opening",
		"avoid shadowing the err variable inside the block",

		// 4. Formatting & linting requests naming real fixture files (30)
		"please format internal/ledger/engine.go",
		"run gofmt on internal/ledger/engine.go",
		"run goimports on internal/payment/gateway.go",
		"sort imports in internal/thermal/controller.go",
		"fix indentation in web/payment-gw/reconciler.ts",
		"run prettier on web/payment-gw/reconciler.ts",
		"run eslint on web/payment-gw/reconciler.ts",
		"format services/thermal-ctrl/regulator.py with black",
		"run ruff on services/thermal-ctrl/regulator.py",
		"fix whitespace in scripts/deploy-ledger.ps1",
		"reindent config/prod.yaml to two spaces",
		"format config/service.json cleanly",
		"fix typo in docs/architecture.md",
		"remove unused imports in internal/ledger/engine.go",
		"lint internal/payment/gateway.go",
		"beautify config/test.yaml",
		"reformat internal/thermal/controller.go",
		"fix trailing spaces in .env.example",
		"sort the imports in web/payment-gw/reconciler.ts",
		"check formatting in scripts/deploy-ledger.ps1",
		"fix spelling in docs/architecture.md",
		"organize imports in services/thermal-ctrl/regulator.py",
		"prettify config/service.json",
		"lint services/thermal-ctrl/regulator.py",
		"fix indentation in config/prod.yaml",
		"format .brain/wiki/overview.md markdown tables",
		"fix typo in .brain/memory/rules.md",
		"remove unused imports from internal/payment/gateway.go",
		"reindent web/payment-gw/reconciler.ts",
		"run gofmt on internal/thermal/controller.go",

		// 5. Generic git / commit / branch / PR workflow chatter (30)
		"show me git status",
		"check git diff for staged files",
		"create a new feature branch from main",
		"squash the last three commits into one",
		"amend the previous commit message",
		"stash my uncommitted changes temporarily",
		"pop the latest git stash entry",
		"list all local and remote git branches",
		"show the last ten commits in one-line log format",
		"cherry-pick that commit onto the release branch",
		"revert the latest merge commit safely",
		"check which files changed in the previous commit",
		"delete the merged local branch cleanup-old",
		"prune stale remote tracking branches",
		"stage only the modified test files",
		"unstage the accidental edit to the readme",
		"show git blame for lines twenty through forty",
		"tag the current commit as a release candidate",
		"write a concise conventional commit message",
		"draft a short pull request summary bullet list",
		"check if my branch is behind upstream main",
		"rebase this branch onto the latest main",
		"abort the interactive rebase and restore state",
		"compare two git tags using shortstat",
		"find which commit introduced a blank line",
		"list untracked files in the working tree",
		"ignore temporary swap files in gitignore",
		"clean untracked build artifacts with dry run",
		"verify the git remote url configuration",
		"show the commit hash of HEAD",

		// 6. Generic test & documentation typo/style edits (30)
		"add a brief doc comment above this helper",
		"fix the broken markdown link formatting",
		"wrap this readme paragraph at eighty columns",
		"convert bullet points to a numbered list",
		"fix capitalization in the section headers",
		"add a blank line between heading and paragraph",
		"remove duplicate periods at the end of sentences",
		"make this unit test table-driven",
		"add t.Helper() to the test assertion helper",
		"use t.TempDir() instead of manual temp cleanup",
		"rename the test subcase to be more descriptive",
		"add a benchmark skeleton for string splitting",
		"check test coverage percentage on this package",
		"run tests with the race detector enabled",
		"update the usage example snippet in markdown",
		"add syntax highlighting language to fenced code block",
		"align the columns in this markdown table",
		"remove trailing blank lines at end of file",
		"ensure the file ends with a single newline",
		"fix a grammatical typo in the comment",
		"replace tabs with spaces in this yaml snippet",
		"add a table of contents placeholder",
		"shorten this verbose log message in the test",
		"mark this slow test to skip under testing.Short()",
		"group subtests using t.Run blocks",
		"assert the exact slice length before indexing",
		"use strings.EqualFold in the case-insensitive test",
		"clear unused fixture variables in the test file",
		"add a comment explaining why the sleep is skipped",
		"format the test failure output with got and want",

		// 7. Generic HTTP / JSON / YAML / CLI boilerplate chatter (30)
		"add json struct tags with omitempty",
		"set Content-Type application/json on the response",
		"return HTTP 204 No Content on empty delete",
		"parse the query string flag with flag.String",
		"add a --verbose boolean CLI flag",
		"decode the request body with json.NewDecoder",
		"pretty-print the JSON output with two-space indent",
		"close resp.Body using defer after checking err",
		"add a five-second timeout to the http.Client",
		"read command-line arguments from os.Args",
		"marshal the map into sorted JSON keys",
		"trim leading and trailing whitespace from input",
		"split comma-separated CLI flag values cleanly",
		"validate that the port number is between 1 and 65535",
		"format timestamps in RFC3339 UTC format",
		"escape HTML entities in the template string",
		"parse a duration string like 500ms with time.ParseDuration",
		"write buffered output using bufio.NewWriter",
		"scan stdin line by line with bufio.Scanner",
		"encode a base64 URL-safe string",
		"join URL path segments without double slashes",
		"set Cache-Control no-store on the header",
		"check if the slice contains a given string",
		"sort a slice of strings case-insensitively",
		"deduplicate a slice of integers preserving order",
		"convert a byte slice to lowercase hex string",
		"parse an integer with strconv.Atoi and fallback",
		"format a floating-point number to two decimals",
		"read an environment variable with a default fallback",
		"exit with status code two on invalid CLI flags",

		// 8. Error-handling / nil-check / logging boilerplate (30)
		"add a nil check before dereferencing the pointer",
		"wrap the returned error using fmt.Errorf %w",
		"check if the error is os.ErrNotExist with errors.Is",
		"return early when the input slice is empty",
		"avoid panicking on an empty map lookup",
		"log the duration in milliseconds at debug level",
		"remove the stray fmt.Println debug statement",
		"propagate context cancellation in the loop",
		"handle io.EOF cleanly when reading the stream",
		"check the error returned by file.Close on write",
		"guard against division by zero before computing ratio",
		"validate that the callback function is not nil",
		"return nil slice instead of empty slice on zero items",
		"combine two cleanup errors with errors.Join",
		"add context.WithTimeout around the subprocess call",
		"avoid swallowing the error in the goroutine",
		"add a bounds check before slicing the array",
		"convert panic recovery into a standard error return",
		"trim newline characters from stderr before logging",
		"use slog.Debug instead of log.Printf here",
		"ensure channel close happens only once",
		"protect the shared map with a sync.Mutex",
		"cancel the derived context via defer cancel()",
		"handle negative capacity argument gracefully",
		"check utf8.ValidString before slicing runes",
		"clamp the retry count between one and five",
		"debounce duplicate blank lines in the output",
		"return a descriptive error when the file is a directory",
		"avoid mutating the caller's input slice in place",
		"reset the bytes.Buffer before reusing it",

		// 9. Turkish editing / refactoring / formatting / git commands (30)
		"bu değişkeni yeniden adlandır",
		"bu dosyayı biçimlendir lütfen",
		"internal/ledger/engine.go dosyasını biçimlendir",
		"internal/payment/gateway.go içindeki yazım hatasını düzelt",
		"gereksiz boşlukları temizle",
		"yorum satırlarını kısalt",
		"döngüyü daha okunaklı hale getir",
		"fonksiyonu iki küçük parçaya böl",
		"satır sonundaki fazla boşlukları sil",
		"import sırasını alfabetik düzenle",
		"değişken adını daha anlaşılır yap",
		"bu if bloğunu erken dönüş ile sadeleştir",
		"test fonksiyonuna kısa bir açıklama ekle",
		"markdown tablosunun sütunlarını hizala",
		"bu satırdaki yazım hatasını düzelt",
		"dosya sonuna tek bir yeni satır ekle",
		"gereksiz parantezleri kaldır",
		"git durumunu kısaca özetle",
		"son commit mesajını düzenle",
		"yeni bir dal oluştur ve ona geç",
		"değişiklikleri geçici olarak rafa kaldır",
		"boş kontrolü ekleyip erken dön",
		"sabiti dosyanın üst kısmına taşı",
		"web/payment-gw/reconciler.ts dosyasını biçimlendir",
		"services/thermal-ctrl/regulator.py dosyasını biçimlendir",
		"scripts/deploy-ledger.ps1 girintilerini düzelt",
		"config/prod.yaml girintisini düzenle",
		"docs/architecture.md içindeki yazım hatasını düzelt",
		"kullanılmayan değişkeni sil",
		"bu listeyi alfabetik olarak sırala",

		// 10. Arithmetic, dates, timezones, shell/editor/tool questions (30)
		"what is 17 times 23?",
		"convert 4096 bytes to kilobytes",
		"how many seconds are in a full day?",
		"what is 2 to the power of 16?",
		"convert 100 degrees Fahrenheit to Celsius",
		"what is the ISO 8601 date format?",
		"how do I exit vim without saving?",
		"what shortcut searches backwards in bash history?",
		"how do I list hidden files with ls?",
		"what does chmod 600 mean in unix?",
		"how do I check disk usage with du?",
		"how do I print the first ten lines with head?",
		"what is the difference between LF and CRLF?",
		"how do I set an environment variable in PowerShell?",
		"how do I check the Go compiler version?",
		"what is the HTTP status code for Not Found?",
		"what is the ASCII code for uppercase A?",
		"how do I convert UTC to Eastern Time?",
		"how many weeks are in a standard year?",
		"what is the hexadecimal value of 255?",
		"how do I unzip a file from the terminal?",
		"how do I count lines in a file with wc?",
		"what does exit code 0 signify in POSIX?",
		"how do I redirect stderr to stdout in bash?",
		"what is a regular expression for digits only?",
		"how do I sort unique lines with sort and uniq?",
		"what is the default port for HTTPS?",
		"how do I check open listening ports locally?",
		"what does UTF-8 BOM look like in hex?",
		"how do I compute sha256sum of a file?",
	}
}
