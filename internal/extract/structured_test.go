package extract_test

import (
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

func TestExtractStructuredYAML(t *testing.T) {
	src := `server:
  timeout: 30s
  memory_limit: 512 MiB
prod:
  db:
    pool_size: 64
`
	fe, err := extract.ExtractBytes("config/app.yaml", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes(.yaml) failed: %v", err)
	}
	if fe.Kind != "structured" || fe.Status != extract.StatusOK {
		t.Fatalf("got kind=%q status=%q", fe.Kind, fe.Status)
	}

	want := []extract.RawClaim{
		{Entity: "server", Attribute: "timeout", Scope: "", ValueRaw: "30", UnitRaw: "s", SourceKind: "structured", LineStart: 2, LineEnd: 2},
		{Entity: "server", Attribute: "memory_limit", Scope: "", ValueRaw: "512", UnitRaw: "MiB", SourceKind: "structured", LineStart: 3, LineEnd: 3},
		{Entity: "prod.db", Attribute: "pool_size", Scope: "prod", ValueRaw: "64", UnitRaw: "", SourceKind: "structured", LineStart: 6, LineEnd: 6},
	}
	for _, w := range want {
		found := false
		for _, c := range fe.Claims {
			if c == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing YAML claim %+v in %+v", w, fe.Claims)
		}
	}
}

func TestExtractStructuredJSON(t *testing.T) {
	src := `{
  "service": {
    "latency_budget": "250 ms",
    "max_conns": 128
  },
  "enabled": true
}
`
	fe, err := extract.ExtractBytes("config/staging.json", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes(.json) failed: %v", err)
	}

	want := []extract.RawClaim{
		{Entity: "service", Attribute: "latency_budget", Scope: "staging", ValueRaw: "250", UnitRaw: "ms", SourceKind: "structured", LineStart: 3, LineEnd: 3},
		{Entity: "service", Attribute: "max_conns", Scope: "staging", ValueRaw: "128", UnitRaw: "", SourceKind: "structured", LineStart: 4, LineEnd: 4},
		{Entity: "staging", Attribute: "enabled", Scope: "staging", ValueRaw: "true", UnitRaw: "", SourceKind: "structured", LineStart: 6, LineEnd: 6},
	}
	for _, w := range want {
		found := false
		for _, c := range fe.Claims {
			if c == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing JSON claim %+v in %+v", w, fe.Claims)
		}
	}
}

func TestExtractStructuredTOML(t *testing.T) {
	src := `# Global config
version = "2.0"

[cache.prod]
ttl = "45 s" # inline comment
max_entries = 10000
`
	fe, err := extract.ExtractBytes("settings.toml", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes(.toml) failed: %v", err)
	}

	want := []extract.RawClaim{
		{Entity: "settings", Attribute: "version", Scope: "", ValueRaw: "2.0", UnitRaw: "", SourceKind: "structured", LineStart: 2, LineEnd: 2},
		{Entity: "cache.prod", Attribute: "ttl", Scope: "prod", ValueRaw: "45", UnitRaw: "s", SourceKind: "structured", LineStart: 5, LineEnd: 5},
		{Entity: "cache.prod", Attribute: "max_entries", Scope: "prod", ValueRaw: "10000", UnitRaw: "", SourceKind: "structured", LineStart: 6, LineEnd: 6},
	}
	for _, w := range want {
		found := false
		for _, c := range fe.Claims {
			if c == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing TOML claim %+v in %+v", w, fe.Claims)
		}
	}
}

func TestExtractStructuredEnvAndSecretRedaction(t *testing.T) {
	secretVal := "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	src := "# Environment config\n" +
		"export APP_PORT=8080\n" +
		"CACHE_TTL=\"60 s\" # ttl\n" +
		"GITHUB_TOKEN=" + secretVal + "\n" +
		"DB_PASSWORD=Sup3rS3cretPass99!\n"

	fe, err := extract.ExtractBytes(".env.prod", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes(.env.prod) failed: %v", err)
	}
	if fe.Kind != "structured" || fe.Status != extract.StatusOK {
		t.Fatalf("got kind=%q status=%q", fe.Kind, fe.Status)
	}

	// All env keys should appear as env symbols without secret values in Signature.
	for _, name := range []string{"APP_PORT", "CACHE_TTL", "GITHUB_TOKEN", "DB_PASSWORD"} {
		found := false
		for _, s := range fe.Symbols {
			if s.Kind == "env" && s.Name == name {
				found = true
				if strings.Contains(s.Signature, secretVal) || strings.Contains(s.Signature, "Sup3rS3cretPass99") {
					t.Errorf("secret leaked in symbol signature: %+v", s)
				}
			}
		}
		if !found {
			t.Errorf("missing env symbol %q in %+v", name, fe.Symbols)
		}
	}

	// Non-secret claims present with prod scope.
	wantClaims := []extract.RawClaim{
		{Entity: "env", Attribute: "APP_PORT", Scope: "prod", ValueRaw: "8080", UnitRaw: "", SourceKind: "structured", LineStart: 2, LineEnd: 2},
		{Entity: "env", Attribute: "CACHE_TTL", Scope: "prod", ValueRaw: "60", UnitRaw: "s", SourceKind: "structured", LineStart: 3, LineEnd: 3},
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
			t.Errorf("missing env claim %+v in %+v", w, fe.Claims)
		}
	}

	// Secret values must NEVER appear raw in Claims or Passages.
	for _, c := range fe.Claims {
		if strings.Contains(c.ValueRaw, secretVal) || strings.Contains(c.ValueRaw, "Sup3rS3cretPass99") {
			t.Errorf("secret leaked in claim: %+v", c)
		}
	}
	for _, p := range fe.Passages {
		if strings.Contains(p.Text, secretVal) || strings.Contains(p.Text, "Sup3rS3cretPass99") {
			t.Errorf("secret leaked in passage: %+v", p)
		}
	}
}

func TestExtractStructuredSecurityAndEdgeRegressions(t *testing.T) {
	t.Run("env_comment_and_sensitive_keys_vs_safe_metadata", func(t *testing.T) {
		gh := "ghp_ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ1234"
		awsSec := "wJalrXUtnFEMI/K7MDENG/bPxRfiCYSECRETVAL"
		src := "# GITHUB_TOKEN=" + gh + "\n" +
			"AWS_SECRET_ACCESS_KEY=" + awsSec + "\n" +
			"API_TOKEN=plainSecretValue\n" +
			"TOKEN_TTL=30s\n" +
			"SECRET_PATH=/etc/app/secrets\n"

		fe, err := extract.ExtractBytes(".env.prod", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes(.env.prod): %v", err)
		}
		// Sensitive env keys still emit env Symbols.
		for _, wantSym := range []string{"AWS_SECRET_ACCESS_KEY", "API_TOKEN", "TOKEN_TTL", "SECRET_PATH"} {
			found := false
			for _, s := range fe.Symbols {
				if s.Kind == "env" && s.Name == wantSym {
					found = true
				}
			}
			if !found {
				t.Errorf("missing env symbol %q in %+v", wantSym, fe.Symbols)
			}
		}
		// Safe metadata keys kept as Claims.
		sawTTL, sawPath := false, false
		for _, c := range fe.Claims {
			if c.Attribute == "TOKEN_TTL" && c.ValueRaw == "30" && c.UnitRaw == "s" {
				sawTTL = true
			}
			if c.Attribute == "SECRET_PATH" && c.ValueRaw == "/etc/app/secrets" {
				sawPath = true
			}
			if c.Attribute == "AWS_SECRET_ACCESS_KEY" || c.Attribute == "API_TOKEN" {
				t.Errorf("sensitive claim leaked: %+v", c)
			}
		}
		if !sawTTL || !sawPath {
			t.Errorf("expected safe metadata claims TOKEN_TTL & SECRET_PATH in %+v", fe.Claims)
		}
		for _, p := range fe.Passages {
			for _, forbidden := range []string{gh, awsSec, "plainSecretValue"} {
				if strings.Contains(p.Text, forbidden) {
					t.Errorf("secret %q leaked into .env passage: %q", forbidden, p.Text)
				}
			}
		}
	})

	t.Run("json_toml_quoted_secrets_and_pem_body", func(t *testing.T) {
		jsonSrc := "{\n  \"api_secret\": \"MySecretPassword\",\n  \"db_password\": \"shortpass\",\n  \"token_ttl\": \"45 s\"\n}\n"
		feJSON, err := extract.ExtractBytes("cfg/app.json", []byte(jsonSrc))
		if err != nil {
			t.Fatalf("json: %v", err)
		}
		for _, c := range feJSON.Claims {
			if c.Attribute == "api_secret" || c.Attribute == "db_password" {
				t.Errorf("JSON secret leaked in claim: %+v", c)
			}
		}
		for _, p := range feJSON.Passages {
			if strings.Contains(p.Text, "MySecretPassword") || strings.Contains(p.Text, "shortpass") {
				t.Errorf("JSON secret leaked in passage: %q", p.Text)
			}
		}

		tomlSrc := "api_secret = \"TomlPlainSecret\"\n" +
			"desc = \"\"\"\nfake_key = 999\n\"\"\"\n" +
			"port = 8080\n"
		feTOML, err := extract.ExtractBytes("cfg/app.toml", []byte(tomlSrc))
		if err != nil {
			t.Fatalf("toml: %v", err)
		}
		sawPort := false
		for _, c := range feTOML.Claims {
			if c.Attribute == "fake_key" {
				t.Errorf("spurious claim emitted inside TOML multiline string: %+v", c)
			}
			if c.Attribute == "api_secret" {
				t.Errorf("TOML secret leaked in claim: %+v", c)
			}
			if c.Attribute == "port" && c.ValueRaw == "8080" {
				sawPort = true
			}
		}
		if !sawPort {
			t.Errorf("expected port=8080 claim in %+v", feTOML.Claims)
		}
		for _, p := range feTOML.Passages {
			if strings.Contains(p.Text, "TomlPlainSecret") {
				t.Errorf("TOML secret leaked in passage: %q", p.Text)
			}
		}

		pemSrc := "header: ok\n" +
			"-----BEGIN RSA PRIVATE KEY-----\n" +
			"MIIEowIBAAKCAQEASECRETBODYLINE1\n" +
			"SECRETBODYLINE2END\n" +
			"-----END RSA PRIVATE KEY-----\n" +
			"footer: safe\n"
		fePEM, err := extract.ExtractBytes("notes/key.txt", []byte(pemSrc))
		if err != nil {
			t.Fatalf("pem text: %v", err)
		}
		for _, p := range fePEM.Passages {
			for _, forbidden := range []string{"BEGIN RSA PRIVATE KEY", "SECRETBODYLINE1", "SECRETBODYLINE2END", "END RSA PRIVATE KEY"} {
				if strings.Contains(p.Text, forbidden) {
					t.Errorf("PEM body line %q leaked into passage: %q", forbidden, p.Text)
				}
			}
			if !strings.Contains(p.Text, "footer: safe") {
				t.Errorf("expected non-secret footer after PEM block, got: %q", p.Text)
			}
		}
	})

	t.Run("yaml_alias_and_duplicate_keys", func(t *testing.T) {
		yamlSrc := "base: &b\n  timeout: 10s\n  timeout: 20s\nclone: *b\n"
		fe, err := extract.ExtractBytes("cfg/dup.yaml", []byte(yamlSrc))
		if err != nil {
			t.Fatalf("yaml alias: %v", err)
		}
		count := 0
		for _, c := range fe.Claims {
			if c.Entity == "base" && c.Attribute == "timeout" {
				count++
			}
			if c.Entity == "clone" {
				t.Errorf("YAML alias node should be skipped: %+v", c)
			}
		}
		if count != 1 {
			t.Errorf("expected deduplicated single timeout claim in same mapping, got %d (%+v)", count, fe.Claims)
		}
	})
}
