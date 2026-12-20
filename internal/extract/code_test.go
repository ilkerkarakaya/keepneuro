package extract_test

import (
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

func TestExtractCodeGoAST(t *testing.T) {
	src := `package auth

import (
	"os"
	"time"
)

const (
	DefaultTTL = 30
	MaxMem     = "512 MiB"
)

type TokenStore interface {
	Get(id string) (string, error)
}

type Manager struct {
	TTL time.Duration
}

func NewManager(ttl time.Duration) *Manager {
	_ = os.Getenv("AUTH_ISSUER")
	_, _ = os.LookupEnv("AUTH_AUDIENCE")
	return &Manager{TTL: ttl}
}

func (m *Manager) Validate(token string) (bool, error) {
	return token != "", nil
}
`
	fe, err := extract.ExtractBytes("internal/auth/manager.go", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes(.go) failed: %v", err)
	}
	if fe.Kind != "code" || fe.Status != extract.StatusOK {
		t.Fatalf("got kind=%q status=%q, want code/ok", fe.Kind, fe.Status)
	}
	if len(fe.Passages) == 0 {
		t.Fatal("expected searchable passages for Go code")
	}

	hasSym := func(kind, name string, line int, sigSub string) {
		t.Helper()
		for _, s := range fe.Symbols {
			if s.Kind == kind && s.Name == name {
				if line > 0 && s.Line != line {
					t.Errorf("symbol %s/%s line=%d, want %d", kind, name, s.Line, line)
				}
				if sigSub != "" && !strings.Contains(s.Signature, sigSub) {
					t.Errorf("symbol %s/%s sig=%q missing %q", kind, name, s.Signature, sigSub)
				}
				return
			}
		}
		t.Errorf("missing symbol kind=%q name=%q in %+v", kind, name, fe.Symbols)
	}

	hasSym("import", "os", 4, "")
	hasSym("import", "time", 5, "")
	hasSym("const", "DefaultTTL", 9, "30")
	hasSym("const", "MaxMem", 10, "512 MiB")
	hasSym("type", "TokenStore", 13, "interface")
	hasSym("type", "Manager", 17, "struct")
	hasSym("func", "NewManager", 21, "func NewManager(ttl time.Duration) *Manager")
	hasSym("method", "Validate", 27, "func (m *Manager) Validate(token string) (bool, error)")
	hasSym("env", "AUTH_ISSUER", 22, "")
	hasSym("env", "AUTH_AUDIENCE", 23, "")

	wantClaims := []extract.RawClaim{
		{Entity: "auth", Attribute: "DefaultTTL", ValueRaw: "30", UnitRaw: "", SourceKind: "code", LineStart: 9, LineEnd: 9},
		{Entity: "auth", Attribute: "MaxMem", ValueRaw: "512", UnitRaw: "MiB", SourceKind: "code", LineStart: 10, LineEnd: 10},
	}
	for _, w := range wantClaims {
		found := false
		for _, c := range fe.Claims {
			if c == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing Go const claim %+v in %+v", w, fe.Claims)
		}
	}
}

func TestExtractCodeMultiLanguage(t *testing.T) {
	cases := []struct {
		name      string
		relPath   string
		src       string
		wantSyms  []extract.Symbol
		forbidSym string
	}{
		{
			name:    "TypeScript",
			relPath: "web/client.ts",
			src: `import { fetchJSON } from "./http";
/*
export function commentedOut() {}
const FAKE = process.env.IGNORED_ENV;
*/
// export class CommentedClass {}
export interface ClientOpts { timeout: number }
export const RETRY_LIMIT = 5;
export class ApiClient {
  run() { return process.env.API_BASE_URL || process.env["API_REGION"] || import.meta.env.VITE_MODE; }
}
export async function buildClient(opts: ClientOpts): Promise<ApiClient> {
  return new ApiClient();
}
export const helperFn = (x: number): number => x + 1;
`,
			wantSyms: []extract.Symbol{
				{Kind: "import", Name: "./http", Line: 1},
				{Kind: "type", Name: "ClientOpts", Line: 7},
				{Kind: "const", Name: "RETRY_LIMIT", Line: 8},
				{Kind: "class", Name: "ApiClient", Line: 9},
				{Kind: "env", Name: "API_BASE_URL", Line: 10},
				{Kind: "env", Name: "API_REGION", Line: 10},
				{Kind: "env", Name: "VITE_MODE", Line: 10},
				{Kind: "func", Name: "buildClient", Line: 12},
				{Kind: "func", Name: "helperFn", Line: 15},
			},
			forbidSym: "commentedOut",
		},
		{
			name:    "Python",
			relPath: "svc/worker.py",
			src: `import os
from pathlib import Path

MAX_WORKERS = 8

class WorkerPool:
    pass

async def run_job(job_id: str) -> bool:
    region = os.getenv("WORKER_REGION")
    queue = os.environ.get("WORKER_QUEUE")
    mode = os.environ["WORKER_MODE"]
    return bool(region and queue and mode)
`,
			wantSyms: []extract.Symbol{
				{Kind: "import", Name: "os", Line: 1},
				{Kind: "import", Name: "pathlib", Line: 2},
				{Kind: "const", Name: "MAX_WORKERS", Line: 4},
				{Kind: "class", Name: "WorkerPool", Line: 6},
				{Kind: "func", Name: "run_job", Line: 9},
				{Kind: "env", Name: "WORKER_REGION", Line: 10},
				{Kind: "env", Name: "WORKER_QUEUE", Line: 11},
				{Kind: "env", Name: "WORKER_MODE", Line: 12},
			},
		},
		{
			name:    "PowerShell",
			relPath: "scripts/deploy.ps1",
			src: `<#
function Ignored-Func {}
#>
class DeployTarget {
    [string]$Name
}
function Invoke-Deploy {
    $envName = $env:DEPLOY_ENV
    $region = $env:CLOUD_REGION
}
`,
			wantSyms: []extract.Symbol{
				{Kind: "class", Name: "DeployTarget", Line: 4},
				{Kind: "func", Name: "Invoke-Deploy", Line: 7},
				{Kind: "env", Name: "DEPLOY_ENV", Line: 8},
				{Kind: "env", Name: "CLOUD_REGION", Line: 9},
			},
			forbidSym: "Ignored-Func",
		},
		{
			name:    "Rust",
			relPath: "crates/engine/src/lib.rs",
			src: `use std::env;
pub const MAX_RETRIES: u32 = 5;
pub struct RaftNode {}
pub async fn commit_epoch() {
    let _ = env::var("RAFT_CLUSTER_ID");
}
`,
			wantSyms: []extract.Symbol{
				{Kind: "import", Name: "std::env", Line: 1},
				{Kind: "const", Name: "MAX_RETRIES", Line: 2},
				{Kind: "type", Name: "RaftNode", Line: 3},
				{Kind: "func", Name: "commit_epoch", Line: 4},
				{Kind: "env", Name: "RAFT_CLUSTER_ID", Line: 5},
			},
		},
		{
			name:    "Kotlin",
			relPath: "services/billing/BillingService.kt",
			src: `import java.time.Instant
data class InvoiceRecord(val id: String)
suspend fun processInvoice(id: String) {
    val key = System.getenv("BILLING_REGION")
}
`,
			wantSyms: []extract.Symbol{
				{Kind: "import", Name: "java.time.Instant", Line: 1},
				{Kind: "class", Name: "InvoiceRecord", Line: 2},
				{Kind: "func", Name: "processInvoice", Line: 3},
				{Kind: "env", Name: "BILLING_REGION", Line: 4},
			},
		},
		{
			name:    "SQL",
			relPath: "migrations/001_init.sql",
			src: `-- initial schema
CREATE TABLE IF NOT EXISTS ledger_entries (id BIGINT PRIMARY KEY);
CREATE INDEX idx_ledger_ts ON ledger_entries(id);
`,
			wantSyms: []extract.Symbol{
				{Kind: "type", Name: "ledger_entries", Line: 2},
				{Kind: "type", Name: "idx_ledger_ts", Line: 3},
			},
		},
		{
			name:    "Terraform",
			relPath: "infra/main.tf",
			src: `resource "aws_s3_bucket" "archive_store" {}
variable "cluster_region" {}
`,
			wantSyms: []extract.Symbol{
				{Kind: "type", Name: "archive_store", Line: 1},
				{Kind: "var", Name: "cluster_region", Line: 2},
			},
		},
		{
			name:    "Dockerfile",
			relPath: "services/api/Dockerfile",
			src: `FROM golang:1.26 AS builder
ENV SERVICE_PORT=8080
`,
			wantSyms: []extract.Symbol{
				{Kind: "type", Name: "builder", Line: 1},
				{Kind: "env", Name: "SERVICE_PORT", Line: 2},
			},
		},
		{
			name:    "Makefile",
			relPath: "Makefile",
			src: `BUILD_TARGET := release
test-all:
	go test ./...
`,
			wantSyms: []extract.Symbol{
				{Kind: "const", Name: "BUILD_TARGET", Line: 1},
				{Kind: "func", Name: "test-all", Line: 2},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fe, err := extract.ExtractBytes(tc.relPath, []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractBytes(%s) failed: %v", tc.relPath, err)
			}
			if fe.Kind != "code" || fe.Status != extract.StatusOK {
				t.Fatalf("got kind=%q status=%q", fe.Kind, fe.Status)
			}
			for _, want := range tc.wantSyms {
				found := false
				for _, got := range fe.Symbols {
					if got.Kind == want.Kind && got.Name == want.Name && got.Line == want.Line {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("missing symbol %+v in %+v", want, fe.Symbols)
				}
			}
			if tc.forbidSym != "" {
				for _, got := range fe.Symbols {
					if got.Name == tc.forbidSym {
						t.Errorf("commented symbol %q should not be extracted: %+v", tc.forbidSym, got)
					}
				}
			}
		})
	}
}

func TestExtractCodeSecurityAndEdgeRegressions(t *testing.T) {
	t.Run("broken_go_syntax_no_panic", func(t *testing.T) {
		src := "package broken\nfunc (\ntype \nconst (\n  =\n)\n"
		fe, err := extract.ExtractBytes("broken.go", []byte(src))
		if err != nil {
			t.Fatalf("unexpected error on broken go: %v", err)
		}
		if fe.Kind != "code" {
			t.Fatalf("got kind=%q", fe.Kind)
		}
	})

	t.Run("code_const_secrets_redacted", func(t *testing.T) {
		goSrc := "package sec\nconst APISecret = \"MySecretPassword\"\nconst SafeLimit = 10\n"
		fe, err := extract.ExtractBytes("sec.go", []byte(goSrc))
		if err != nil {
			t.Fatalf("go sec: %v", err)
		}
		for _, c := range fe.Claims {
			if strings.Contains(c.ValueRaw, "MySecretPassword") {
				t.Errorf("Go const secret leaked in claim: %+v", c)
			}
		}
		for _, s := range fe.Symbols {
			if strings.Contains(s.Signature, "MySecretPassword") {
				t.Errorf("Go const secret leaked in symbol signature: %+v", s)
			}
		}
		for _, p := range fe.Passages {
			if strings.Contains(p.Text, "MySecretPassword") {
				t.Errorf("Go const secret leaked in passage: %q", p.Text)
			}
		}

		// Dockerfile space-separated ENV/ARG secrets must also be redacted fail-closed.
		dfSrc := "FROM alpine:3.20\nENV DB_PASSWORD MyDockerSpaceSecret99\nARG API_SECRET OtherSecret42\nENV SERVICE_PORT 8080\n"
		dfe, err := extract.ExtractBytes("services/api/Dockerfile", []byte(dfSrc))
		if err != nil {
			t.Fatalf("dockerfile extract: %v", err)
		}
		for _, p := range dfe.Passages {
			if strings.Contains(p.Text, "MyDockerSpaceSecret99") || strings.Contains(p.Text, "OtherSecret42") {
				t.Errorf("Dockerfile space-separated secret leaked in passage: %+v", p)
			}
		}
		for _, s := range dfe.Symbols {
			if strings.Contains(s.Signature, "MyDockerSpaceSecret99") || strings.Contains(s.Signature, "OtherSecret42") {
				t.Errorf("Dockerfile space-separated secret leaked in symbol: %+v", s)
			}
		}
		for _, c := range dfe.Claims {
			if strings.Contains(c.ValueRaw, "MyDockerSpaceSecret99") || strings.Contains(c.ValueRaw, "OtherSecret42") {
				t.Errorf("Dockerfile space-separated secret leaked in claim: %+v", c)
			}
		}
	})

	t.Run("inline_hash_comments_ignored_in_py_and_ps", func(t *testing.T) {
		pySrc := "x = 1 # os.getenv(\"IGNORED_PY_ENV\")\nreal = os.getenv(\"REAL_PY_ENV\")\n"
		fePy, err := extract.ExtractBytes("app.py", []byte(pySrc))
		if err != nil {
			t.Fatalf("py: %v", err)
		}
		for _, s := range fePy.Symbols {
			if s.Name == "IGNORED_PY_ENV" {
				t.Errorf("commented Python env leaked: %+v", s)
			}
		}
		psSrc := "$x = 1 # $env:IGNORED_PS_ENV\n$y = $env:REAL_PS_ENV\n"
		fePS, err := extract.ExtractBytes("app.ps1", []byte(psSrc))
		if err != nil {
			t.Fatalf("ps: %v", err)
		}
		for _, s := range fePS.Symbols {
			if s.Name == "IGNORED_PS_ENV" {
				t.Errorf("commented PowerShell env leaked: %+v", s)
			}
		}
	})
}
