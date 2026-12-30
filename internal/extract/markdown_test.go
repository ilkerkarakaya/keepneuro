package extract_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
)

func TestExtractMarkdownFrontmatterAndClaims(t *testing.T) {
	src := `---
id: auth-service
title: Authentication Service
status: active
scope: prod
timeout: 30 s
retries: 3
tags:
  - auth
  - security
summary: This is a very long prose summary that exceeds one hundred and twenty characters so it should be skipped from structured frontmatter raw claims extraction completely.
---

# Auth

Overview paragraph.

## Token TTL

Access tokens expire after 15 minutes.
`
	fe, err := extract.ExtractBytes("docs/auth.md", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes failed: %v", err)
	}
	if fe.Kind != "markdown" || fe.Status != extract.StatusOK {
		t.Fatalf("got kind=%q status=%q, want markdown/ok", fe.Kind, fe.Status)
	}
	if fe.Frontmatter["id"] != "auth-service" || fe.Frontmatter["status"] != "active" {
		t.Fatalf("unexpected frontmatter: %#v", fe.Frontmatter)
	}

	assertClaim := func(entity, attr, val, unit, scope, kind string) {
		t.Helper()
		for _, c := range fe.Claims {
			if c.Entity == entity && c.Attribute == attr && c.ValueRaw == val && c.UnitRaw == unit && c.Scope == scope && c.SourceKind == kind {
				if c.LineStart <= 0 || c.LineEnd < c.LineStart {
					t.Errorf("invalid line range for claim %+v", c)
				}
				return
			}
		}
		t.Errorf("missing claim entity=%q attr=%q val=%q unit=%q scope=%q kind=%q in %+v",
			entity, attr, val, unit, scope, kind, fe.Claims)
	}

	assertClaim("auth-service", "timeout", "30", "s", "prod", "structured")
	assertClaim("auth-service", "retries", "3", "", "prod", "structured")
	assertClaim("auth-service", "status", "active", "", "prod", "structured")

	for _, c := range fe.Claims {
		if c.Attribute == "tags" || c.Attribute == "summary" {
			t.Errorf("expected list/long-prose field %q to be skipped, got %+v", c.Attribute, c)
		}
		if c.SourceKind == "prose" {
			t.Errorf("prose numbers must not be emitted as claims: %+v", c)
		}
	}
}

func TestExtractMarkdownHeadingsChunkingAndFences(t *testing.T) {
	p1 := strings.Repeat("Alpha paragraph text for chunk sizing. ", 15) // ~585 chars
	p2 := strings.Repeat("Beta paragraph text for chunk sizing. ", 15)  // ~570 chars
	src := "# Top\n\n" +
		"## Auth\n\n" +
		"### Token TTL\n\n" +
		p1 + "\n\n" +
		p2 + "\n\n" +
		"```markdown\n" +
		"# Fake Heading Inside Fence\n" +
		"| Fake | Table |\n" +
		"| --- | --- |\n" +
		"| NoClaim | 999 ms |\n" +
		"```\n\n" +
		"~~~\n" +
		"## Another Fake Heading\n" +
		"~~~\n\n" +
		"## Billing\n\n" +
		"Billing note.\n"

	fe, err := extract.ExtractBytes("guide.md", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes failed: %v", err)
	}

	var ttlPassages []extract.Passage
	var billingFound bool
	for _, p := range fe.Passages {
		if strings.Contains(p.HeadingPath, "Fake Heading") {
			t.Errorf("fenced heading leaked into HeadingPath: %q", p.HeadingPath)
		}
		if p.HeadingPath == "Top > Auth > Token TTL" {
			ttlPassages = append(ttlPassages, p)
		}
		if p.HeadingPath == "Top > Billing" {
			billingFound = true
			if p.LineStart != 22 || p.LineEnd != 24 {
				t.Errorf("billing passage lines = %d..%d, want 22..24 (text=%q)", p.LineStart, p.LineEnd, p.Text)
			}
		}
	}
	if len(ttlPassages) < 2 {
		t.Fatalf("expected long section to split into >=2 passages (~900 chars), got %d: %+v", len(ttlPassages), ttlPassages)
	}
	if ttlPassages[0].LineStart != 5 {
		t.Errorf("first TTL passage LineStart = %d, want 5", ttlPassages[0].LineStart)
	}
	if ttlPassages[1].LineStart <= ttlPassages[0].LineEnd {
		t.Errorf("expected non-overlapping line ranges: %+v then %+v", ttlPassages[0], ttlPassages[1])
	}
	if !billingFound {
		t.Errorf("missing Top > Billing passage in %+v", fe.Passages)
	}
	if len(fe.Claims) != 0 {
		t.Errorf("expected zero claims from fenced table, got %+v", fe.Claims)
	}
}

func TestExtractMarkdownTablesAndScopes(t *testing.T) {
	src := `# Limits

## Production Budgets

| Service | Timeout | Memory | Utilization | Scope |
| --- | ---: | --- | --- | --- |
| API Gateway | 30 s | 512 MiB | 100 % | prod |
| Worker | 250 ms | 256MiB | 80% | staging |

## Env Matrix

| Setting | Dev | Prod |
| --- | --- | --- |
| PoolSize | 4 | 64 |
`
	fe, err := extract.ExtractBytes("docs/limits.md", []byte(src))
	if err != nil {
		t.Fatalf("ExtractBytes failed: %v", err)
	}

	want := []extract.RawClaim{
		{Entity: "API Gateway", Attribute: "Timeout", Scope: "prod", ValueRaw: "30", UnitRaw: "s", SourceKind: "table", LineStart: 7, LineEnd: 7},
		{Entity: "API Gateway", Attribute: "Memory", Scope: "prod", ValueRaw: "512", UnitRaw: "MiB", SourceKind: "table", LineStart: 7, LineEnd: 7},
		{Entity: "API Gateway", Attribute: "Utilization", Scope: "prod", ValueRaw: "100", UnitRaw: "%", SourceKind: "table", LineStart: 7, LineEnd: 7},
		{Entity: "Worker", Attribute: "Timeout", Scope: "staging", ValueRaw: "250", UnitRaw: "ms", SourceKind: "table", LineStart: 8, LineEnd: 8},
		{Entity: "Worker", Attribute: "Memory", Scope: "staging", ValueRaw: "256", UnitRaw: "MiB", SourceKind: "table", LineStart: 8, LineEnd: 8},
		{Entity: "Worker", Attribute: "Utilization", Scope: "staging", ValueRaw: "80", UnitRaw: "%", SourceKind: "table", LineStart: 8, LineEnd: 8},
		{Entity: "PoolSize", Attribute: "Dev", Scope: "dev", ValueRaw: "4", UnitRaw: "", SourceKind: "table", LineStart: 14, LineEnd: 14},
		{Entity: "PoolSize", Attribute: "Prod", Scope: "prod", ValueRaw: "64", UnitRaw: "", SourceKind: "table", LineStart: 14, LineEnd: 14},
	}

	for _, w := range want {
		found := false
		for _, got := range fe.Claims {
			if got == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing expected table claim %+v\nall claims: %+v", w, fe.Claims)
		}
	}
}

func TestExtractMarkdownEdgeAndSecurityRegressions(t *testing.T) {
	t.Run("horizontal_rules_not_discarded_as_frontmatter", func(t *testing.T) {
		src := "---\r\nBody text between horizontal rules.\r\n---\r\n\r\n# Real Heading\r\n\r\nAfter heading.\r\n"
		fe, err := extract.ExtractBytes("notes/hr.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes: %v", err)
		}
		if fe.Frontmatter != nil {
			t.Errorf("expected nil frontmatter for horizontal rules, got %#v", fe.Frontmatter)
		}
		var sawBody, sawHeading bool
		for _, p := range fe.Passages {
			if strings.Contains(p.Text, "Body text between horizontal rules.") {
				sawBody = true
			}
			if p.HeadingPath == "Real Heading" {
				sawHeading = true
			}
		}
		if !sawBody || !sawHeading {
			t.Errorf("expected both body and heading preserved, got %+v", fe.Passages)
		}
	})

	t.Run("inline_triple_backticks_and_four_backtick_fence", func(t *testing.T) {
		src := "```inlineCode``` does not open a fence.\n\n" +
			"# Visible Heading\n\n" +
			"````markdown\n" +
			"```\n" +
			"# Hidden Inside 4-Backtick Fence\n" +
			"````\n\n" +
			"## After Fence\n\n" +
			"Done.\n"
		fe, err := extract.ExtractBytes("notes/fences.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes: %v", err)
		}
		var sawVisible, sawAfter bool
		for _, p := range fe.Passages {
			if strings.Contains(p.HeadingPath, "Hidden Inside") {
				t.Errorf("4-backtick fence closed prematurely: %+v", p)
			}
			if p.HeadingPath == "Visible Heading" {
				sawVisible = true
			}
			if p.HeadingPath == "Visible Heading > After Fence" {
				sawAfter = true
			}
		}
		if !sawVisible || !sawAfter {
			t.Errorf("missing expected headings after inline backticks/4-backtick fence: %+v", fe.Passages)
		}
	})

	t.Run("frontmatter_and_table_secret_redaction_and_alias", func(t *testing.T) {
		src := "---\n" +
			"id: sec-doc\n" +
			"api_secret: PlainFrontmatterSecret\n" +
			"anchor: &a\n" +
			"  k: v\n" +
			"alias: *a\n" +
			"---\n\n" +
			"| Service | Password | Timeout |\n" +
			"| --- | --- | --- |\n" +
			"| AuthDB | TableSecretPass99 | 15 s |\n"
		fe, err := extract.ExtractBytes("docs/sec.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes: %v", err)
		}
		if _, leaked := fe.Frontmatter["api_secret"]; leaked {
			t.Errorf("frontmatter secret leaked into Frontmatter map: %#v", fe.Frontmatter)
		}
		if _, hasAlias := fe.Frontmatter["alias"]; hasAlias {
			t.Errorf("frontmatter YAML alias should be skipped: %#v", fe.Frontmatter)
		}
		for _, c := range fe.Claims {
			if strings.Contains(c.ValueRaw, "PlainFrontmatterSecret") || strings.Contains(c.ValueRaw, "TableSecretPass99") {
				t.Errorf("secret leaked in Markdown claim: %+v", c)
			}
		}
		for _, p := range fe.Passages {
			if strings.Contains(p.Text, "PlainFrontmatterSecret") || strings.Contains(p.Text, "TableSecretPass99") {
				t.Errorf("secret leaked in Markdown passage: %q", p.Text)
			}
		}
	})

	t.Run("secret_in_heading_and_table_entity_scope_unit_redacted", func(t *testing.T) {
		secretKey := "AKIA" + "IOSFODNN7EXAMPLE"
		src := "# Release " + secretKey + "\n\n" +
			"Safe body paragraph.\n\n" +
			"| Entity | Timeout | Scope | Unit |\n" +
			"| --- | --- | --- | --- |\n" +
			"| " + secretKey + " | 10 s | prod | ms |\n" +
			"| Worker | 20 | " + secretKey + " | " + secretKey + " |\n"
		fe, err := extract.ExtractBytes("docs/head-sec.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes: %v", err)
		}
		for _, p := range fe.Passages {
			if strings.Contains(p.HeadingPath, secretKey) || strings.Contains(p.Text, secretKey) {
				t.Errorf("secret leaked in heading or passage: heading=%q text=%q", p.HeadingPath, p.Text)
			}
		}
		for _, c := range fe.Claims {
			if strings.Contains(c.Entity, secretKey) || strings.Contains(c.Scope, secretKey) ||
				strings.Contains(c.UnitRaw, secretKey) || strings.Contains(c.ValueRaw, secretKey) {
				t.Errorf("secret leaked in table claim: %+v", c)
			}
		}
	})

	t.Run("normal_markdown_with_rule_marker_example_still_redacts_tables", func(t *testing.T) {
		src := "# Architecture Notes\n\n" +
			"Example marker format: `<!-- kn-rule:start {\"id\":\"demo\"} -->`.\n\n" +
			"| Service | Password | Timeout |\n" +
			"| --- | --- | --- |\n" +
			"| AuthDB | TableSecretPass99 | 15 s |\n"
		fe, err := extract.ExtractBytes("docs/ARCHITECTURE.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes: %v", err)
		}
		for _, p := range fe.Passages {
			if strings.Contains(p.Text, "TableSecretPass99") {
				t.Fatalf("table Password column secret leaked when doc contained kn-rule marker example: %q", p.Text)
			}
		}
		sawTimeoutClaim := false
		for _, c := range fe.Claims {
			if strings.Contains(c.ValueRaw, "TableSecretPass99") {
				t.Fatalf("table Password secret leaked into claim: %+v", c)
			}
			if strings.EqualFold(c.Attribute, "Timeout") && strings.Contains(c.ValueRaw, "15") {
				sawTimeoutClaim = true
			}
		}
		if !sawTimeoutClaim {
			t.Fatalf("expected normal Markdown table Timeout claim to be extracted, got claims=%+v", fe.Claims)
		}
	})

	t.Run("rules_md_redacts_table_password_columns_in_plain_and_rule_blocks", func(t *testing.T) {
		src := "# Project Rules\n\n" +
			"| Service | Password | Timeout |\n" +
			"| --- | --- | --- |\n" +
			"| PlainDB | TablePlainSecret88 | 15 s |\n" +
			"| A\\|B | EscapedPipeSecret77 | 18 s |\n" +
			"| A\\\\| BackslashPipeSecret66 | 19 s |\n\n" +
			"<!-- kn-rule:start {\"id\":\"rule-tbl\",\"kind\":\"rule\",\"status\":\"active\",\"scope\":\"prod\"} -->\n" +
			"| Service | Password | Timeout |\n" +
			"| --- | --- | --- |\n" +
			"| RuleDB | TableRuleSecret99 | 20 s |\n" +
			"| C\\|D | EscapedRuleSecret55 | 25 s |\n" +
			"<!-- kn-rule:end -->\n"
		fe, err := extract.ExtractBytes("brain/memory/rules.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes rules.md: %v", err)
		}
		for _, p := range fe.Passages {
			for _, leak := range []string{"TablePlainSecret88", "EscapedPipeSecret77", "BackslashPipeSecret66", "TableRuleSecret99", "EscapedRuleSecret55"} {
				if strings.Contains(p.Text, leak) {
					t.Fatalf("table Password column secret %q leaked in brain/memory/rules.md passage: %q", leak, p.Text)
				}
			}
		}
	})

	t.Run("normal_markdown_escaped_pipe_preserves_password_column_redaction", func(t *testing.T) {
		src := "# Ops Table\n\n" +
			"| Service | Password | Timeout |\n" +
			"| --- | --- | --- |\n" +
			"| A\\|B | NormalEscapedSecret44 | 20 s |\n" +
			"| C\\\\| NormalBackslashSecret33 | 30 s |\n"
		fe, err := extract.ExtractBytes("docs/ops.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes ops.md: %v", err)
		}
		for _, p := range fe.Passages {
			if strings.Contains(p.Text, "NormalEscapedSecret44") || strings.Contains(p.Text, "NormalBackslashSecret33") {
				t.Fatalf("escaped-pipe table Password secret leaked in normal Markdown: %q", p.Text)
			}
		}
		for _, c := range fe.Claims {
			if strings.Contains(c.ValueRaw, "NormalEscapedSecret44") || strings.Contains(c.ValueRaw, "NormalBackslashSecret33") {
				t.Fatalf("escaped-pipe table Password secret leaked into claims: %+v", c)
			}
		}
	})

	t.Run("malformed_yaml_evidence_alias_marks_invalid_frontmatter", func(t *testing.T) {
		src := "---\nschema_version: 2\nid: dec-broken\nevidence: *missing\n---\nBroken YAML frontmatter.\n"
		fe, err := extract.ExtractBytes("brain/memory/decisions/broken.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes broken.md: %v", err)
		}
		if fe.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected invalid YAML frontmatter sentinel, got frontmatter=%+v", fe.Frontmatter)
		}
	})

	t.Run("single_column_bold_header_and_yaml_tilde_table_redaction", func(t *testing.T) {
		src := "---\nschema_version: 2\nnote: |\n  ~~~\n---\n# Secrets\n\n" +
			"| Password |\n| --- |\n| SingleColSecret99 |\nPipelessSingleColSecret66\n\n" +
			"| [Password][access] | Timeout |\n| --- | --- |\nPipelessMultiColSecret55\n\n" +
			"| Service | **[Password](docs/access(v2))** | `API_Key` | Timeout |\n" +
			"| --- | --- | --- | --- |\n" +
			"| AuthDB | BoldHeaderSecret88 | CodeHeaderSecret77 | 15 s |\n" +
			"| CorpDB | MyExampleCorpProd99!#7x | SafeTok | 10 s |\n\n" +
			"> | Service | Password |\n" +
			"> | --- | --- |\n" +
			"> | QuotedDB | BlockquoteSecret44 |\n\n" +
			"- > | [Password]( <docs/a (b)> \"title ) text\" ) |\n" +
			"  > | --- |\n" +
			"  > | ListQuoteSecret22 |\n\n" +
			"| [Password](docs/team's.md \"title\") |\n" +
			"| --- |\n" +
			"| ApostropheDestSecret11 |\n\n" +
			"| [Password<!-- ] -->](docs/comment.md)\n" +
			"| ---\n" +
			"| HtmlCommentSingleColSecret01\n\n" +
			"[Password<span data-x=\"]\"></span>](docs/tag.md) |\n" +
			"--- |\n" +
			"TrailingPipeSingleColSecret02 |\n\n" +
			"| [Password<span data-x=\">]\"></span>](docs/attr-gt.md) |\n" +
			"| --- |\n" +
			"| QuotedHTMLAttrGtSecret03 |\n\n" +
			"| [Password `a `` ]` ](docs/codespan.md) |\n" +
			"| --- |\n" +
			"| ExactBacktickCodeSpanSecret04 |\n\n" +
			"- | Name |\n" +
			"  | --- |\n" +
			"  | Demo |\n" +
			"- | Password |\n" +
			"  | --- |\n" +
			"  | AdjacentListTableSecret05 |\n\n" +
			"| Service | Password |\n" +
			"| --- | --- |\n" +
			"| AuthDB | SeparatorBodyRowSecret06 |\n" +
			"| --- |\n\n" +
			"Standalone PEM body line:\n" +
			"p9Q3rS6tU9vW2xY5zA8bC1dE4fG7hI0jK3lM6nO9pQ2rS5tU8vW1xY4zA7bC0dE==\n\n" +
			"> > | [Password](<docs/a (b)>) |\n" +
			"> > | --- |\n" +
			"> > | NestedQuoteSecret33 |\n"
		fe, err := extract.ExtractBytes("docs/tables.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes tables.md: %v", err)
		}
		for _, p := range fe.Passages {
			for _, leak := range []string{"SingleColSecret99", "PipelessSingleColSecret66", "PipelessMultiColSecret55", "BoldHeaderSecret88", "CodeHeaderSecret77", "MyExampleCorpProd99!#7x", "BlockquoteSecret44", "ListQuoteSecret22", "ApostropheDestSecret11", "HtmlCommentSingleColSecret01", "TrailingPipeSingleColSecret02", "QuotedHTMLAttrGtSecret03", "ExactBacktickCodeSpanSecret04", "AdjacentListTableSecret05", "SeparatorBodyRowSecret06", "p9Q3rS6tU9vW2xY5zA8bC1dE4fG7hI0jK3lM6nO9pQ2rS5tU8vW1xY4zA7bC0dE", "NestedQuoteSecret33"} {
				if strings.Contains(p.Text, leak) {
					t.Fatalf("secret %q leaked from extracted Markdown table: %q", leak, p.Text)
				}
			}
		}
		sanitized := strings.Join(extract.SanitizeMarkdownTableLines(strings.Split(src, "\n")), "\n")
		for _, leak := range []string{"SingleColSecret99", "PipelessSingleColSecret66", "PipelessMultiColSecret55", "BoldHeaderSecret88", "CodeHeaderSecret77", "MyExampleCorpProd99!#7x", "BlockquoteSecret44", "ListQuoteSecret22", "ApostropheDestSecret11", "HtmlCommentSingleColSecret01", "TrailingPipeSingleColSecret02", "QuotedHTMLAttrGtSecret03", "ExactBacktickCodeSpanSecret04", "AdjacentListTableSecret05", "SeparatorBodyRowSecret06", "NestedQuoteSecret33"} {
			if strings.Contains(sanitized, leak) {
				t.Fatalf("secret %q leaked from SanitizeMarkdownTableLines (with YAML tilde fence): %q", leak, sanitized)
			}
		}
	})

	t.Run("indented_yaml_dashes_do_not_close_frontmatter_prematurely", func(t *testing.T) {
		src := "---\nschema_version: 2\nid: dec-indent\nnote: |\n  ---\nevidence:\n  - path: src/policy.go\n---\nBody text.\n"
		fe, err := extract.ExtractBytes("brain/memory/decisions/indent.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes indent.md: %v", err)
		}
		if _, ok := fe.Frontmatter["evidence"]; !ok {
			t.Fatalf("indented '---' prematurely closed YAML frontmatter and dropped evidence: %+v", fe.Frontmatter)
		}
	})

	t.Run("unclosed_wiki_frontmatter_and_quoted_evidence_fail_closed", func(t *testing.T) {
		src := "---\n\"evidence\": [missing.go]\n# Broker Wiki\nBody text.\n"
		fe, err := extract.ExtractBytes("brain/wiki/broker.md", []byte(src))
		if err != nil {
			t.Fatalf("ExtractBytes wiki: %v", err)
		}
		if fe.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected unclosed brain/wiki frontmatter to fail closed, got %+v", fe.Frontmatter)
		}
	})

	t.Run("secret_evidence_hash_fails_closed_and_leading_space_key_preserved", func(t *testing.T) {
		srcSecret := "---\nschema_version: 2\nid: dec-ev-sec\nevidence_hashes:\n  docs/ghp_1234567890abcdef1234567890abcdef1234.md: \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n---\nBody.\n"
		feSec, err := extract.ExtractBytes("brain/memory/decisions/sec.md", []byte(srcSecret))
		if err != nil {
			t.Fatalf("ExtractBytes sec: %v", err)
		}
		if feSec.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected secret-dropped evidence_hashes entry to fail closed as __invalid_yaml__, got %+v", feSec.Frontmatter)
		}
		srcSpace := "---\nschema_version: 2\nid: dec-ev-space\nevidence_hashes:\n  \" docs/a.txt\": \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n---\nBody.\n"
		feSp, err := extract.ExtractBytes("brain/memory/decisions/sp.md", []byte(srcSpace))
		if err != nil {
			t.Fatalf("ExtractBytes sp: %v", err)
		}
		eh, ok := feSp.Frontmatter["evidence_hashes"].(map[string]any)
		if !ok || eh[" docs/a.txt"] == nil || eh["docs/a.txt"] != nil {
			t.Fatalf("expected leading space preserved in evidence_hashes key, got %+v", feSp.Frontmatter["evidence_hashes"])
		}
		// P1-16E: a subsequent valid/empty evidence_hashes entry must NEVER overwrite an earlier invalid evidence field.
		srcOverwrite := "---\nschema_version: 2\nid: dec-ev-ow\nevidence:\n  - docs/ghp_1234567890abcdef1234567890abcdef1234.md\nevidence_hashes: {}\n---\nBody.\n"
		feOW, err := extract.ExtractBytes("brain/memory/decisions/ow.md", []byte(srcOverwrite))
		if err != nil {
			t.Fatalf("ExtractBytes ow: %v", err)
		}
		if feOW.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected subsequent empty evidence_hashes not to overwrite earlier invalid evidence sentinel, got %+v", feOW.Frontmatter)
		}
		// P1-18E: empty YAML map key inside evidence_hashes must fail closed rather than silently dropping to empty.
		srcEmptyKey := "---\nschema_version: 2\nid: dec-ev-empty-key\nevidence_hashes:\n  \"\": invalid\n---\nBody.\n"
		feEK, err := extract.ExtractBytes("brain/memory/decisions/ek.md", []byte(srcEmptyKey))
		if err != nil {
			t.Fatalf("ExtractBytes ek: %v", err)
		}
		if feEK.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected empty evidence_hashes key to fail closed as __invalid_yaml__, got %+v", feEK.Frontmatter)
		}
		// P1-19C: YAML merge key (<<) must fail closed so merged mappings can never smuggle or bypass evidence pinning.
		srcMerge := "---\nschema_version: 2\nid: dec-ev-merge\n<<: {evidence_hashes: {missing.go: invalid}}\n---\nBody.\n"
		feMerge, err := extract.ExtractBytes("brain/memory/decisions/merge.md", []byte(srcMerge))
		if err != nil {
			t.Fatalf("ExtractBytes merge: %v", err)
		}
		if feMerge.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected YAML merge key << to fail closed as __invalid_yaml__, got %+v", feMerge.Frontmatter)
		}
		// Sol P1-2: top-level YAML alias key representing evidence_hashes must fail closed.
		srcAliasKey := "---\nschema_version: 2\nid: dec-ev-alias-key\nanchor_holder: &eh evidence_hashes\n*eh:\n  missing.go: invalid\n---\nBody.\n"
		feAlias, err := extract.ExtractBytes("brain/memory/decisions/alias-key.md", []byte(srcAliasKey))
		if err != nil {
			t.Fatalf("ExtractBytes alias-key: %v", err)
		}
		if feAlias.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected top-level YAML alias key *eh to fail closed as __invalid_yaml__, got %+v", feAlias.Frontmatter)
		}
		// Sol Tur-15 P1-1: mixed-case Evidence_Hashes MUST normalize to canonical lowercase evidence_hashes,
		// and explicit null evidence_hashes/evidence MUST fail closed as __invalid_yaml__.
		srcUpper := "---\nschema_version: 2\nid: dec-ev-upper\nEvidence_Hashes:\n  missing.go: invalid\n---\nBody.\n"
		feUpper, err := extract.ExtractBytes("brain/memory/decisions/upper.md", []byte(srcUpper))
		if err != nil {
			t.Fatalf("ExtractBytes upper: %v", err)
		}
		if _, ok := feUpper.Frontmatter["evidence_hashes"].(map[string]any); !ok {
			t.Fatalf("expected mixed-case Evidence_Hashes normalized under lowercase evidence_hashes, got %+v", feUpper.Frontmatter)
		}
		srcNull := "---\nschema_version: 2\nid: dec-ev-null\nevidence_hashes: null\n---\nBody.\n"
		feNull, err := extract.ExtractBytes("brain/memory/decisions/null.md", []byte(srcNull))
		if err != nil {
			t.Fatalf("ExtractBytes null: %v", err)
		}
		if feNull.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected explicit null evidence_hashes to fail closed as __invalid_yaml__, got %+v", feNull.Frontmatter)
		}
		// Sol Tur-16 P1-1: malformed/unclosed YAML flow mapping outside brain/memory/ carrying evidence_hashes must fail closed.
		srcFlow := "---\n{id: doc-flow, evidence_hashes: *missing}\n---\nBody.\n"
		feFlow, err := extract.ExtractBytes("docs/flow.md", []byte(srcFlow))
		if err != nil {
			t.Fatalf("ExtractBytes flow: %v", err)
		}
		if feFlow.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected malformed flow-mapping evidence_hashes in docs/ to fail closed as __invalid_yaml__, got %+v", feFlow.Frontmatter)
		}
		srcFlowQuotedSpace := "---\n{id: doc-flow-qs, \"evidence_hashes \": *missing}\n---\nBody.\n"
		feFlowQS, err := extract.ExtractBytes("docs/flow-qs.md", []byte(srcFlowQuotedSpace))
		if err != nil {
			t.Fatalf("ExtractBytes flow-qs: %v", err)
		}
		if feFlowQS.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected quoted-space flow-mapping evidence_hashes in docs/ to fail closed as __invalid_yaml__, got %+v", feFlowQS.Frontmatter)
		}
		// Sol Tur-18 P1-1: Unicode-escaped malformed YAML keys (e.g. "\u0065vidence_hashes ") in docs/
		// must fail closed without regex heuristics.
		srcEsc := "---\n{id: doc-esc, \"\\u0065vidence_hashes \": *missing}\n---\nBody.\n"
		feEsc, err := extract.ExtractBytes("docs/esc.md", []byte(srcEsc))
		if err != nil {
			t.Fatalf("ExtractBytes esc: %v", err)
		}
		if feEsc.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected unicode-escaped malformed YAML frontmatter in docs/ to fail closed as __invalid_yaml__, got %+v", feEsc.Frontmatter)
		}
		// Sol Tur-19 P1-1: unclosed YAML 1.2 explicit key (`? evidence_hashes`, no `:`) in docs/ must fail closed.
		srcExplicitQ := "---\n? evidence_hashes\nBody without colon.\n"
		feEQ, err := extract.ExtractBytes("docs/explicit-q.md", []byte(srcExplicitQ))
		if err != nil {
			t.Fatalf("ExtractBytes explicit-q: %v", err)
		}
		if feEQ.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected unclosed explicit YAML key `? evidence_hashes` in docs/ to fail closed as __invalid_yaml__, got %+v", feEQ.Frontmatter)
		}
		// Sol Tur-20 P1-1: prose URLs (`https://...`) and timestamps (`12:30`) between horizontal rules `---`
		// MUST NOT be misclassified as malformed YAML frontmatter and MUST remain indexed in passages.
		srcHRURL := "---\nKılavuz https://example.org/guide adresinde (saat 12:30).\n---\n\n# Real Heading\n"
		feHRURL, err := extract.ExtractBytes("docs/hr-url.md", []byte(srcHRURL))
		if err != nil {
			t.Fatalf("ExtractBytes hr-url: %v", err)
		}
		if feHRURL.Frontmatter != nil {
			t.Fatalf("expected horizontal-rule prose URL to have nil Frontmatter, got %+v", feHRURL.Frontmatter)
		}
		foundURL := false
		for _, p := range feHRURL.Passages {
			if strings.Contains(p.Text, "https://example.org/guide") {
				foundURL = true
				break
			}
		}
		if !foundURL {
			t.Fatalf("expected horizontal-rule prose URL preserved in passages, got %+v", feHRURL.Passages)
		}
		// Quoted-key YAML 1.2 without space after `:` (`"evidence_hashes":*missing`) still fails closed.
		srcQuotedNoSpace := "---\n\"evidence_hashes\":*missing\n---\nBody.\n"
		feQNS, err := extract.ExtractBytes("docs/quoted-nospace.md", []byte(srcQuotedNoSpace))
		if err != nil {
			t.Fatalf("ExtractBytes quoted-nospace: %v", err)
		}
		if feQNS.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected quoted-key YAML without space after colon to fail closed, got %+v", feQNS.Frontmatter)
		}
		// Sol Tur-21 P1-1: prose placeholders with inline braces (`Use {project} ...`) between `---`
		// MUST NOT trigger malformed YAML detection and MUST remain indexed in passages.
		srcHRBrace := "---\nUse {project} to select the workspace.\n---\n\n# Real Heading\n"
		feHRBrace, err := extract.ExtractBytes("docs/hr-brace.md", []byte(srcHRBrace))
		if err != nil {
			t.Fatalf("ExtractBytes hr-brace: %v", err)
		}
		if feHRBrace.Frontmatter != nil {
			t.Fatalf("expected horizontal-rule prose placeholder {project} to have nil Frontmatter, got %+v", feHRBrace.Frontmatter)
		}
		foundBrace := false
		for _, p := range feHRBrace.Passages {
			if strings.Contains(p.Text, "Use {project} to select the workspace.") {
				foundBrace = true
				break
			}
		}
		if !foundBrace {
			t.Fatalf("expected horizontal-rule prose {project} preserved in passages, got %+v", feHRBrace.Passages)
		}
		// Root-level flow mapping after comment/anchor/tag still fails closed.
		srcTaggedFlow := "---\n# comment\n&a !map {evidence_hashes, *missing\n---\nBody.\n"
		feTF, err := extract.ExtractBytes("docs/tagged-flow.md", []byte(srcTaggedFlow))
		if err != nil {
			t.Fatalf("ExtractBytes tagged-flow: %v", err)
		}
		if feTF.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected malformed tagged root flow mapping to fail closed, got %+v", feTF.Frontmatter)
		}
		// Sol Tur-22 P1-1: explicit YAML 1.2 document-start marker (`--- {evidence_hashes, *missing}`
		// or `--- ? evidence_hashes`) inside outer `---` delimiters must fail closed.
		srcExplicitDocStart := "---\n--- {evidence_hashes, *missing}\n---\nBody.\n"
		feEDS, err := extract.ExtractBytes("docs/explicit-doc-start.md", []byte(srcExplicitDocStart))
		if err != nil {
			t.Fatalf("ExtractBytes explicit-doc-start: %v", err)
		}
		if feEDS.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected explicit YAML document-start flow mapping to fail closed, got %+v", feEDS.Frontmatter)
		}
		srcExplicitDocQ := "---\n--- ? evidence_hashes\n---\nBody.\n"
		feEDQ, err := extract.ExtractBytes("docs/explicit-doc-q.md", []byte(srcExplicitDocQ))
		if err != nil {
			t.Fatalf("ExtractBytes explicit-doc-q: %v", err)
		}
		if feEDQ.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected explicit YAML document-start ? key to fail closed, got %+v", feEDQ.Frontmatter)
		}
		// Sol Tur-23 P1-1: YAML directive (`%YAML 1.1`) followed by bare `---` document-start line
		// must fail closed rather than silently dropping evidence_hashes verification.
		srcYAMLDirective := "---\n%YAML 1.1\n---\nevidence_hashes: {source.go: invalid}\n...\nBody.\n"
		feYD, err := extract.ExtractBytes("docs/yaml-directive.md", []byte(srcYAMLDirective))
		if err != nil {
			t.Fatalf("ExtractBytes yaml-directive: %v", err)
		}
		if feYD.Frontmatter["evidence_hashes"] != "__invalid_yaml__" {
			t.Fatalf("expected %%YAML directive before bare --- to fail closed, got %+v", feYD.Frontmatter)
		}
		// Sol Tur-24 P1-2: Markdown tables enclosed between horizontal rules (`---`) inside
		// brain/memory/rules.md body (after real frontmatter) OR at line 1 of a document MUST
		// still have Password columns redacted rather than skipped as frontmatter.
		srcRulesHRTable := "---\nschema_version: 2\nid: rules-doc\n---\n---\n| User | Password |\n| --- | --- |\n| admin | RulesHRTableSecret42 |\n---\n"
		feRulesHR, err := extract.ExtractBytes("brain/memory/rules.md", []byte(srcRulesHRTable))
		if err != nil {
			t.Fatalf("ExtractBytes rules.md HR table: %v", err)
		}
		for _, p := range feRulesHR.Passages {
			if strings.Contains(p.Text, "RulesHRTableSecret42") {
				t.Fatalf("password cell leaked in rules.md body HR table: %q", p.Text)
			}
		}
		srcLeadingHRTable := "---\n| User | Password |\n| --- | --- |\n| admin | LeadingHRTableSecret99 |\n---\n"
		maskedLeading := strings.Join(extract.SanitizeMarkdownTableLines(strings.Split(srcLeadingHRTable, "\n")), "\n")
		if strings.Contains(maskedLeading, "LeadingHRTableSecret99") {
			t.Fatalf("password cell leaked from SanitizeMarkdownTableLines on leading HR table: %q", maskedLeading)
		}
		// Sol Tur-25 P1-1: a table cell mentioning `kn-rule:end` inside brain/memory/rules.md MUST NOT
		// detach the row or subsequent rows from Password column redaction.
		srcRulesEndCell := "---\nschema_version: 2\nid: rules-doc\n---\n| User | Password |\n| --- | --- |\n| kn-rule:end | RulesCellEndSecret11 |\n| bob | RulesAfterEndSecret22 |\n"
		feRulesEnd, err := extract.ExtractBytes("brain/memory/rules.md", []byte(srcRulesEndCell))
		if err != nil {
			t.Fatalf("ExtractBytes rules.md kn-rule:end cell: %v", err)
		}
		for _, p := range feRulesEnd.Passages {
			if strings.Contains(p.Text, "RulesCellEndSecret11") || strings.Contains(p.Text, "RulesAfterEndSecret22") {
				t.Fatalf("password cell leaked in rules.md table with kn-rule:end cell: %q", p.Text)
			}
		}
		// Sol Tur-25 P1-2: polyglot leading `---` block that is BOTH valid YAML AND a Markdown table
		// MUST still have Password cells masked by SanitizeMarkdownTableLines.
		srcPolyglot := "---\nService: staging | Password\n --- | ---\n admin | maviorman\n---\n"
		maskedPolyglot := strings.Join(extract.SanitizeMarkdownTableLines(strings.Split(srcPolyglot, "\n")), "\n")
		if strings.Contains(maskedPolyglot, "maviorman") {
			t.Fatalf("password cell leaked from polyglot YAML/table leading block: %q", maskedPolyglot)
		}
		// Sol Tur-26 P1-1: a table immediately followed by `<!-- kn-rule:end -->` in brain/memory/rules.md
		// MUST preserve the exact rule boundary (following paragraph stays a separate passage) while masking passwords.
		srcRuleBoundary := "---\nschema_version: 2\nid: rules-doc\n---\n<!-- kn-rule:start {\"id\":\"rule-tbl\"} -->\n| User | Password |\n| --- | --- |\n| admin | RuleBoundarySecret77 |\n<!-- kn-rule:end -->\nFollowing outside rule paragraph.\n"
		feRB, err := extract.ExtractBytes("brain/memory/rules.md", []byte(srcRuleBoundary))
		if err != nil {
			t.Fatalf("ExtractBytes rules.md boundary: %v", err)
		}
		if len(feRB.Passages) < 2 {
			t.Fatalf("expected separate rule passage and following paragraph passage, got %+v", feRB.Passages)
		}
		if strings.Contains(feRB.Passages[0].Text, "RuleBoundarySecret77") {
			t.Fatalf("password leaked in rule table passage: %q", feRB.Passages[0].Text)
		}
		if strings.Contains(feRB.Passages[0].Text, "Following outside rule paragraph.") {
			t.Fatalf("kn-rule:end marker was swallowed by table masking and absorbed outside text: %q", feRB.Passages[0].Text)
		}
		// Sol Tur-26 P1-2:
		// (a) Unclosed `~~~` in one YAML block scalar MUST NOT disable table masking in a subsequent YAML scalar.
		srcYAMLMultiScalar := "---\na: |\n  ~~~\nb: |\n  | User | Password |\n  | --- | --- |\n  | admin | YAMLSecondScalarSecret88 |\n---\nBody.\n"
		maskedYAMLMS := strings.Join(extract.SanitizeMarkdownTableLines(strings.Split(srcYAMLMultiScalar, "\n")), "\n")
		if strings.Contains(maskedYAMLMS, "YAMLSecondScalarSecret88") {
			t.Fatalf("password leaked in second YAML block scalar after unclosed tilde fence: %q", maskedYAMLMS)
		}
		// (b) Unclosed fence inside a list item (`- ~~~` and `- item\n  ~~~`) MUST close when dedented
		// to a top-level table in BOTH ExtractBytes AND SanitizeMarkdownTableLines.
		for _, tc := range []struct {
			name, src, secret string
		}{
			{
				name:   "list_marker_unclosed_fence",
				src:    "- ~~~\n  unclosed\n\n| User | Password |\n| --- | --- |\n| admin | ListMarkerFenceSecret11 |\n",
				secret: "ListMarkerFenceSecret11",
			},
			{
				name:   "list_continuation_unclosed_fence",
				src:    "- item\n  ~~~\n  unclosed\n\n| User | Password |\n| --- | --- |\n| admin | ListContFenceSecret22 |\n",
				secret: "ListContFenceSecret22",
			},
			{
				name:   "nested_list_return_to_outer_unclosed_fence",
				src:    "- ust\n  - alt\n\n  ~~~\n  ornek\n\n| User | Password |\n| --- | --- |\n| admin | NestedListReturnFenceSecret33 |\n",
				secret: "NestedListReturnFenceSecret33",
			},
			{
				name:   "tab_indented_not_a_fence",
				src:    "\t~~~\n\n| User | Password |\n| --- | --- |\n| admin | TabNotFenceSecret44 |\n",
				secret: "TabNotFenceSecret44",
			},
			{
				name:   "list_nested_quote_fence_then_top_quote_table",
				src:    "- item\n  > ~~~\n  > unclosed\n> | User | Password |\n> | --- | --- |\n> | admin | QuoteAfterListQuoteSecret55 |\n",
				secret: "QuoteAfterListQuoteSecret55",
			},
			{
				name:   "two_level_quote_list_fence_then_outer_quote_table",
				src:    "> - item\n>   > ~~~\n>   > unclosed\n> > | User | Password |\n> > | --- | --- |\n> > | admin | TwoLevelQuoteFenceSecret66 |\n",
				secret: "TwoLevelQuoteFenceSecret66",
			},
			{
				name:   "list_interleaved_quote_closed_fence_then_table",
				src:    "- > ~~~\n  > code\n  > ~~~\n  > | User | Password |\n  > | --- | --- |\n  > | admin | ListQuoteClosedFenceSecret77 |\n",
				secret: "ListQuoteClosedFenceSecret77",
			},
			{
				name:   "list_interleaved_quote_blank_closes_inner_quote_fence",
				src:    "- > ~~~\n  > unclosed\n\n  > | User | Password |\n  > | --- | --- |\n  > | admin | ListQuoteBlankBreakSecret88 |\n",
				secret: "ListQuoteBlankBreakSecret88",
			},
			{
				name:   "tab_after_quote_closing_fence_then_table",
				src:    "> ~~~\n> code\n>\t ~~~\n> | User | Password |\n> | --- | --- |\n> | admin | QuoteTabCloseFenceSecret91 |\n",
				secret: "QuoteTabCloseFenceSecret91",
			},
			{
				name:   "html_comment_containing_tilde_fence_then_table",
				src:    "<!--\n~~~\n-->\n\n| User | Password |\n| --- | --- |\n| admin | HtmlCommentFenceSecret92 |\n",
				secret: "HtmlCommentFenceSecret92",
			},
			{
				name:   "nested_list_table_then_indented_fence_then_table",
				src:    "- a\n  - | Col1 | Col2 |\n    | --- | --- |\n    ~~~\n\n    ~~~\n\n    | User | Password |\n    | --- | --- |\n    | admin | NestedListTableFenceSecret93 |\n",
				secret: "NestedListTableFenceSecret93",
			},
			{
				name:   "sensitive_table_row_named_password_before_dash_row",
				src:    "| User | Password |\n| --- | --- |\n| Password | maviorman94 |\n| --- | --- |\n| secret95 | ok |\n| admin | maviorman97 |\n",
				secret: "maviorman94",
			},
			{
				name:   "sensitive_table_row_named_password_preserves_old_sensitive_col",
				src:    "| User | Password |\n| --- | --- |\n| Password | maviorman94 |\n| --- | --- |\n| secret95 | ok |\n| admin | maviorman97 |\n",
				secret: "maviorman97",
			},
			{
				name:   "sensitive_table_row_named_password_masks_new_sensitive_col",
				src:    "| User | Password |\n| --- | --- |\n| Password | maviorman94 |\n| --- | --- |\n| secret95 | ok |\n| admin | maviorman97 |\n",
				secret: "secret95",
			},
		} {
			feLF, err := extract.ExtractBytes("docs/"+tc.name+".md", []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractBytes %s: %v", tc.name, err)
			}
			for _, p := range feLF.Passages {
				if strings.Contains(p.Text, tc.secret) {
					t.Fatalf("%s: password %q leaked in ExtractBytes: %q", tc.name, tc.secret, p.Text)
				}
			}
			maskedLF := strings.Join(extract.SanitizeMarkdownTableLines(strings.Split(tc.src, "\n")), "\n")
			if strings.Contains(maskedLF, tc.secret) {
				t.Fatalf("%s: password %q leaked in SanitizeMarkdownTableLines: %q", tc.name, tc.secret, maskedLF)
			}
		}
		// Sol Tur-31 P1-2: multiline YAML block scalar table MUST be column-masked in fe.Frontmatter too.
		srcYAMLNoteTable := "---\nid: doc-yaml-table\nnote: |\n  | User | Password |\n  | --- | --- |\n  | admin | YAMLFrontmatterSecret96 |\n---\nBody.\n"
		feYN, err := extract.ExtractBytes("docs/yaml-note-table.md", []byte(srcYAMLNoteTable))
		if err != nil {
			t.Fatalf("ExtractBytes yaml-note-table: %v", err)
		}
		if noteStr, ok := feYN.Frontmatter["note"].(string); !ok || strings.Contains(noteStr, "YAMLFrontmatterSecret96") {
			t.Fatalf("password cell leaked into YAML Frontmatter scalar: %q", noteStr)
		}
		// Sol Tur-31 P1-3: HTML comment containing `~~~` MUST NOT suppress subsequent real headings and claims.
		srcHTMLCommentReal := "<!--\n~~~\n-->\n\n# Real After Comment\n\n| Service | Timeout |\n| --- | --- |\n| api | 250 ms |\n"
		feHC, err := extract.ExtractBytes("docs/html-comment-real.md", []byte(srcHTMLCommentReal))
		if err != nil {
			t.Fatalf("ExtractBytes html-comment-real: %v", err)
		}
		if len(feHC.Claims) == 0 {
			t.Fatalf("HTML comment with ~~~ suppressed real table claims: %+v", feHC)
		}
		foundHeading := false
		for _, p := range feHC.Passages {
			if strings.Contains(p.HeadingPath, "Real After Comment") {
				foundHeading = true
				break
			}
		}
		if !foundHeading {
			t.Fatalf("HTML comment with ~~~ suppressed real heading: %+v", feHC.Passages)
		}
		// Sol Tur-31 P1-4: `  >\t ~~~` (2 leading spaces + `>` + tab + space + `~~~`) is a valid
		// CommonMark fenced code block (tab advances col 3 -> col 4, minus 1 optional space = 0 spaces + 1 space = 1 space),
		// so an example table inside it MUST NOT emit claims.
		srcIndentedQuoteTabFence := "  >\t ~~~\n  > | Service | Timeout |\n  > | --- | --- |\n  > | api | 999 ms |\n  > ~~~\n"
		feQTF, err := extract.ExtractBytes("docs/quote-tab-fence.md", []byte(srcIndentedQuoteTabFence))
		if err != nil {
			t.Fatalf("ExtractBytes quote-tab-fence: %v", err)
		}
		if len(feQTF.Claims) != 0 {
			t.Fatalf("expected 0 claims inside valid `  >\\t ~~~` fenced block, got %+v", feQTF.Claims)
		}
		// Sol Tur-32 P1-2 & Sol Tur-33 P1-1/P1-2: YAML folded (`>-`), double-quoted multiline,
		// and mixed optional-edge-pipe folded tables MUST be redacted across BOTH Frontmatter AND RawClaims.
		for _, tc := range []struct {
			name   string
			src    string
			secret string
		}{
			{
				name:   "yaml-folded-table",
				src:    "---\nid: doc-yaml-folded\nnote: >-\n  | User | Password |\n  | --- | --- |\n  | admin | YAMLFoldedSecret98 |\n---\nBody.\n",
				secret: "YAMLFoldedSecret98",
			},
			{
				name:   "yaml-quoted-folded",
				src:    "---\nid: doc-yaml-quoted-folded\nnote: \"| User | Password |\n  | --- | --- |\n  | admin | YAMLQuotedFoldedSecret99 |\"\n---\nBody.\n",
				secret: "YAMLQuotedFoldedSecret99",
			},
			{
				name:   "yaml-mixed-optional-pipes-folded",
				src:    "---\nid: doc-yaml-mixed-pipes\nnote: \"| User | Password\n  --- | ---\n  admin | MixedPipeSecret101\"\n---\nBody.\n",
				secret: "MixedPipeSecret101",
			},
			{
				name:   "yaml-hex-escaped-pipe-folded",
				src:    "---\nid: doc-yaml-hex-pipe\nnote: \"User \\x7c Password\n  --- | ---\n  admin | HexPipeSecret102\"\n---\nBody.\n",
				secret: "HexPipeSecret102",
			},
			{
				name:   "yaml-hex-escaped-header-and-short-secret-folded",
				src:    "---\nid: doc-yaml-hex-hdr\nnote: \"User \\u007c \\x50assword\n  --- | ---\n  admin | 42\"\n---\nBody.\n",
				secret: "42",
			},
			{
				name:   "yaml-cr-separated-table",
				src:    "---\nid: doc-yaml-cr\nnote: \"User | Password\\r--- | ---\\radmin | CRSecret105\"\n---\nBody.\n",
				secret: "CRSecret105",
			},
			{
				name:   "yaml-nel-escaped-pipe-table",
				src:    "---\nid: doc-yaml-nel\nnote: \"User \\x7c Password\\N--- | ---\\Nadmin | NELSecret109\"\n---\nBody.\n",
				secret: "NELSecret109",
			},
			{
				name:   "yaml-folded-clip-trailing-lf-table",
				src:    "---\nid: doc-yaml-clip\nnote: >\n  User | Password\n  --- | ---\n  admin | FoldedClip112\n---\nBody.\n",
				secret: "FoldedClip112",
			},
			{
				name:   "yaml-hex85-nel-table",
				src:    "---\nid: doc-yaml-hex85\nnote: \"User \\x7c Password\\x85--- | ---\\x85admin | Hex85Secret113\"\n---\nBody.\n",
				secret: "Hex85Secret113",
			},
			{
				name:   "yaml-folded-trailing-hex85-short-secret",
				src:    "---\nid: doc-yaml-trailing-hex85\nnote: \"User | Password\n  --- | ---\n  admin | 77\\x85\"\n---\nBody.\n",
				secret: "77",
			},
			{
				name:   "yaml-mixed-folded-and-escaped-lf-both-tables-first",
				src:    "---\nid: doc-yaml-mixed-both\nnote: \"User | Password\n  --- | ---\n  admin | MixedFirstSecret117\\n\\n| User | Password |\\n| --- | --- |\\n| root | MixedSecondSecret118 |\"\n---\nBody.\n",
				secret: "MixedFirstSecret117",
			},
			{
				name:   "yaml-mixed-folded-and-escaped-lf-both-tables-second",
				src:    "---\nid: doc-yaml-mixed-both2\nnote: \"User | Password\n  --- | ---\n  admin | MixedFirstSecret117\\n\\n| User | Password |\\n| --- | --- |\\n| root | MixedSecondSecret118 |\"\n---\nBody.\n",
				secret: "MixedSecondSecret118",
			},
		} {
			feY, err := extract.ExtractBytes("docs/"+tc.name+".md", []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractBytes %s: %v", tc.name, err)
			}
			if noteStr, ok := feY.Frontmatter["note"].(string); !ok || strings.Contains(noteStr, tc.secret) {
				t.Fatalf("%s: password cell %q leaked into YAML Frontmatter: %q", tc.name, tc.secret, noteStr)
			}
			for _, c := range feY.Claims {
				if strings.Contains(c.ValueRaw, tc.secret) || strings.Contains(c.Attribute, tc.secret) {
					t.Fatalf("%s: password cell %q leaked into structured RawClaim: %+v", tc.name, tc.secret, c)
				}
			}
			for _, p := range feY.Passages {
				if strings.Contains(p.Text, tc.secret) {
					t.Fatalf("%s: password cell %q leaked into Passage: %q", tc.name, tc.secret, p.Text)
				}
			}
		}
		// Sol Tur-32 P1-3: HTML comment immediately after a table (0 blank lines) MUST NOT be
		// consumed by the table loop and suppress subsequent real headings and claims.
		srcTableThenComment := "| Key | Val |\n| --- | --- |\n| a | 1 |\n<!--\n~~~\n-->\n# Real Heading After Table Comment\n\n| Service | Timeout |\n| --- | --- |\n| api | 350 ms |\n"
		feTTC, err := extract.ExtractBytes("docs/table-then-comment.md", []byte(srcTableThenComment))
		if err != nil {
			t.Fatalf("ExtractBytes table-then-comment: %v", err)
		}
		foundAfterTTC := false
		for _, p := range feTTC.Passages {
			if strings.Contains(p.HeadingPath, "Real Heading After Table Comment") {
				foundAfterTTC = true
				break
			}
		}
		if !foundAfterTTC {
			t.Fatalf("HTML comment right after table suppressed real heading: %+v", feTTC.Passages)
		}
		foundTimeoutClaim := false
		for _, c := range feTTC.Claims {
			if c.ValueRaw == "350" && c.UnitRaw == "ms" {
				foundTimeoutClaim = true
				break
			}
		}
		if !foundTimeoutClaim {
			t.Fatalf("HTML comment right after table suppressed real table claim (350 ms): %+v", feTTC.Claims)
		}
		// Sol Tur-32 P1-4: `- >\t  ~~~` and `> \t~~~` MUST use global document column for tab stops
		// so valid fenced code blocks inside list+quote containers never emit example table claims.
		for _, tc := range []struct {
			name string
			src  string
		}{
			{
				name: "list_quote_tab_two_spaces_fence",
				src:  "- >\t  ~~~\n  > | Service | Timeout |\n  > | --- | --- |\n  > | api | 777 ms |\n  > ~~~\n",
			},
			{
				name: "quote_space_tab_fence",
				src:  "> \t~~~\n> | Service | Timeout |\n> | --- | --- |\n> | api | 888 ms |\n> ~~~\n",
			},
		} {
			feLQT, err := extract.ExtractBytes("docs/"+tc.name+".md", []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractBytes %s: %v", tc.name, err)
			}
			if len(feLQT.Claims) != 0 {
				t.Fatalf("%s: expected 0 claims inside valid tab-indented fenced block, got %+v", tc.name, feLQT.Claims)
			}
		}
		// Sol Tur-33 P1-3: a valid tab-indented fence (`> \t~~~`) immediately after a blockquote
		// table (0 blank lines) MUST terminate the table loop so the fence opens properly,
		// suppresses the example table inside it (999 ms), closes on `> ~~~`, and preserves
		// real table claims after it (450 ms).
		srcQuoteTableThenTabFence := "> | Key | Val |\n> | --- | --- |\n> | a | 1 |\n> \t~~~\n> | Service | Timeout |\n> | --- | --- |\n> | fake | 999 ms |\n> ~~~\n> | Service | Timeout |\n> | --- | --- |\n> | real | 450 ms |\n"
		feQTT, err := extract.ExtractBytes("docs/quote-table-then-tab-fence.md", []byte(srcQuoteTableThenTabFence))
		if err != nil {
			t.Fatalf("ExtractBytes quote-table-then-tab-fence: %v", err)
		}
		found450 := false
		for _, c := range feQTT.Claims {
			if c.ValueRaw == "999" {
				t.Fatalf("fenced example claim 999 ms leaked after blockquote table + >\\t~~~: %+v", feQTT.Claims)
			}
			if c.ValueRaw == "450" && c.UnitRaw == "ms" {
				found450 = true
			}
		}
		if !found450 {
			t.Fatalf("expected real table claim 450 ms after >\\t~~~ ... >~~~ block, got %+v", feQTT.Claims)
		}
		// Sol Tur-34 P1-2: adjacent sensitive table with 0 blank lines MUST NOT leak a numeric
		// password/PIN into structured RawClaims under the previous table's column header.
		srcAdjPin := "| Service | Timeout |\n| --- | --- |\n| api | 250 ms |\n| User | Password |\n| --- | --- |\n| admin | 9876 |\n"
		feAP, err := extract.ExtractBytes("docs/adjacent-pin-table.md", []byte(srcAdjPin))
		if err != nil {
			t.Fatalf("ExtractBytes adjacent-pin-table: %v", err)
		}
		for _, c := range feAP.Claims {
			if strings.Contains(c.ValueRaw, "9876") || strings.Contains(c.Entity, "admin") {
				t.Fatalf("numeric password/PIN leaked into table RawClaims across adjacent tables: %+v", feAP.Claims)
			}
		}
		for _, p := range feAP.Passages {
			if strings.Contains(p.Text, "9876") {
				t.Fatalf("numeric password/PIN leaked into Passage across adjacent tables: %q", p.Text)
			}
		}
		// Sol Tur-34 P1-3: 4-space indented code block at doc start (or after heading / paragraph)
		// MUST NOT emit fake table claims, while a real table inside nested list items still does.
		for _, tc := range []struct {
			name string
			src  string
		}{
			{
				name: "indented_code_doc_start_table",
				src:  "    | Service | Timeout |\n    | --- | --- |\n    | api | 666 ms |\n",
			},
			{
				name: "indented_code_after_heading_table",
				src:  "# Example\n    | Service | Timeout |\n    | --- | --- |\n    | api | 667 ms |\n",
			},
			{
				name: "indented_4space_after_paragraph_table",
				src:  "Intro text\n    | Service | Timeout |\n    | --- | --- |\n    | api | 668 ms |\n",
			},
		} {
			feIC, err := extract.ExtractBytes("docs/"+tc.name+".md", []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractBytes %s: %v", tc.name, err)
			}
			if len(feIC.Claims) != 0 {
				t.Fatalf("%s: expected 0 claims from 4-space indented example table, got %+v", tc.name, feIC.Claims)
			}
		}
		// Positive control: real table nested inside 2-level list (4 spaces consumed by 2 list items -> innerIndent 0).
		srcNestedListReal := "- a\n  - b\n    | Service | Timeout |\n    | --- | --- |\n    | api | 510 ms |\n"
		feNLR, err := extract.ExtractBytes("docs/nested-list-real-table.md", []byte(srcNestedListReal))
		if err != nil {
			t.Fatalf("ExtractBytes nested-list-real-table: %v", err)
		}
		found510 := false
		for _, c := range feNLR.Claims {
			if c.ValueRaw == "510" && c.UnitRaw == "ms" {
				found510 = true
			}
		}
		if !found510 {
			t.Fatalf("expected real 510 ms table claim inside 2-level nested list, got %+v", feNLR.Claims)
		}
		// Sol Tur-35 P1-2: two adjacent sensitive tables where row 3 (`| Password | maviorman106 |`)
		// becomes the next table's header MUST take headers from maskedBody so `maviorman106` NEVER
		// leaks into RawClaim.Attribute even when a later row holds a placeholder value.
		srcAdjHeaderSecret := "| User | Password |\n| --- | --- |\n| Password | maviorman106 |\n| --- | --- |\n| admin | example |\n"
		feAHS, err := extract.ExtractBytes("docs/adj-header-secret.md", []byte(srcAdjHeaderSecret))
		if err != nil {
			t.Fatalf("ExtractBytes adj-header-secret: %v", err)
		}
		for _, c := range feAHS.Claims {
			if strings.Contains(c.Attribute, "maviorman106") || strings.Contains(c.ValueRaw, "maviorman106") || strings.Contains(c.Entity, "maviorman106") {
				t.Fatalf("redacted secret leaked into RawClaim via adjacent header: %+v", feAHS.Claims)
			}
		}
		for _, p := range feAHS.Passages {
			if strings.Contains(p.Text, "maviorman106") {
				t.Fatalf("redacted secret leaked into Passage: %q", p.Text)
			}
		}
		// Sol Tur-35 P1-3: CommonMark 4.1 thematic break (`- - -`) takes precedence over list items,
		// so a following 4-space indented example table is an indented code block (0 claims).
		srcThematicIndented := "- - -\n    | Service | Timeout |\n    | --- | --- |\n    | api | 669 ms |\n"
		feTI, err := extract.ExtractBytes("docs/thematic-break-indented-table.md", []byte(srcThematicIndented))
		if err != nil {
			t.Fatalf("ExtractBytes thematic-break-indented-table: %v", err)
		}
		if len(feTI.Claims) != 0 {
			t.Fatalf("expected 0 claims after `- - -` thematic break + 4-space indented table, got %+v", feTI.Claims)
		}
		// Sol Tur-35 P1-4: HTML character references (`&#80;assword`, `&#x50;assword`, `Pass&shy;word`)
		// in sensitive table headers MUST redact short numeric passwords across BOTH Passage.Text and RawClaims.
		for _, tc := range []struct {
			name string
			hdr  string
		}{
			{name: "html_dec_entity_password", hdr: "&#80;assword"},
			{name: "html_hex_entity_password", hdr: "&#x50;assword"},
			{name: "html_shy_entity_password", hdr: "Pass&shy;word"},
			{name: "html_case_sensitive_zwsp_password", hdr: "Pass&ZeroWidthSpace;word"},
			{name: "html_case_sensitive_nbsp_apikey", hdr: "API&NonBreakingSpace;Key"},
			{name: "html_multi_space_apikey", hdr: "API  Key"},
			{name: "html_nbsp_plus_space_apikey", hdr: "API&NonBreakingSpace; Key"},
		} {
			srcEnt := "| User | " + tc.hdr + " |\n| --- | --- |\n| admin | 77 |\n"
			feEnt, err := extract.ExtractBytes("docs/"+tc.name+".md", []byte(srcEnt))
			if err != nil {
				t.Fatalf("ExtractBytes %s: %v", tc.name, err)
			}
			for _, p := range feEnt.Passages {
				if strings.Contains(p.Text, "77") {
					t.Fatalf("%s: short numeric password leaked into Passage.Text: %q", tc.name, p.Text)
				}
			}
			for _, c := range feEnt.Claims {
				if strings.Contains(c.ValueRaw, "77") {
					t.Fatalf("%s: short numeric password leaked into RawClaim.ValueRaw: %+v", tc.name, c)
				}
			}
		}
		// Sol Tur-35 P1-5: linear O(n) worst-case performance on large malformed table headers
		// (unclosed '[', repeated '[a](<x', large header + many rows) and long YAML continuation chains.
		tStart := time.Now()
		unclosedHdr := "| " + strings.Repeat("[", 100000) + " | Password |\n| --- | --- |\n| a | LinearSecret107 |\n"
		feLin1, err := extract.ExtractBytes("docs/linear-brackets.md", []byte(unclosedHdr))
		if err != nil {
			t.Fatalf("ExtractBytes linear-brackets: %v", err)
		}
		for _, p := range feLin1.Passages {
			if strings.Contains(p.Text, "LinearSecret107") {
				t.Fatalf("LinearSecret107 leaked in linear-brackets test")
			}
		}
		pointyHdr := "| " + strings.Repeat("[a](<x", 20000) + "> | Password |\n| --- | --- |\n" + strings.Repeat("| k | LinearSecret109 |\n", 500)
		feLinPointy, err := extract.ExtractBytes("docs/linear-pointy-links.md", []byte(pointyHdr))
		if err != nil {
			t.Fatalf("ExtractBytes linear-pointy-links: %v", err)
		}
		for _, p := range feLinPointy.Passages {
			if strings.Contains(p.Text, "LinearSecret109") {
				t.Fatalf("LinearSecret109 leaked in linear-pointy-links test")
			}
		}
		// Sol Tur-36 P1-5: unmatched bare inline destinations (`[a]((` repeated before trailing ` )`)
		// MUST run in linear O(n) time via O(1) bareDestIndex lookups.
		bareParenHdr := "| " + strings.Repeat("[a]((", 50000) + " ) | Password |\n| --- | --- |\n| k | LinearSecret114 |\n"
		feLinBare, err := extract.ExtractBytes("docs/linear-bare-parens.md", []byte(bareParenHdr))
		if err != nil {
			t.Fatalf("ExtractBytes linear-bare-parens: %v", err)
		}
		for _, p := range feLinBare.Passages {
			if strings.Contains(p.Text, "LinearSecret114") {
				t.Fatalf("LinearSecret114 leaked in linear-bare-parens test")
			}
		}
		// Sol Tur-36 Ek P1 & Sol Tur-37 P1-2: CommonMark 4.6 Types 1..5 opaque HTML blocks
		// (`<pre>`, `<?`, `<!DOCTYPE`, `<![CDATA[`) MUST suppress example table claims inside them
		// while preserving real claims after closing tags.
		for _, tc := range []struct {
			name string
			src  string
		}{
			{
				name: "type1_pre_block",
				src:  "| Key | Val |\n| --- | --- |\n| a | 1 |\n<pre>\n| Service | Timeout |\n| --- | --- |\n| fake | 999 ms |\n</pre>\n\n| Service | Timeout |\n| --- | --- |\n| real | 455 ms |\n",
			},
			{
				name: "type5_cdata_block",
				src:  "<![CDATA[\n| Service | Timeout |\n| --- | --- |\n| fake | 999 ms |\n]]>\n\n| Service | Timeout |\n| --- | --- |\n| real | 455 ms |\n",
			},
			{
				name: "type3_pi_block",
				src:  "<?xml\n| Service | Timeout |\n| --- | --- |\n| fake | 999 ms |\n?>\n\n| Service | Timeout |\n| --- | --- |\n| real | 455 ms |\n",
			},
			{
				name: "type6_div_block",
				src:  "<div>\n| Service | Timeout |\n| --- | --- |\n| fake | 999 ms |\n</div>\n\n| Service | Timeout |\n| --- | --- |\n| real | 455 ms |\n",
			},
		} {
			feH, err := extract.ExtractBytes("docs/"+tc.name+".md", []byte(tc.src))
			if err != nil {
				t.Fatalf("ExtractBytes %s: %v", tc.name, err)
			}
			found455 := false
			for _, c := range feH.Claims {
				if c.ValueRaw == "999" {
					t.Fatalf("%s: example claim 999 ms inside raw HTML block leaked into RawClaims: %+v", tc.name, feH.Claims)
				}
				if c.ValueRaw == "455" && c.UnitRaw == "ms" {
					found455 = true
				}
			}
			if !found455 {
				t.Fatalf("%s: expected real claim 455 ms after closing HTML block, got %+v", tc.name, feH.Claims)
			}
		}
		// Sol Tur-37 P1-4, P1-5, P1-6: wide YAML table with repeated cells, wide-then-many-narrow
		// adjacent sensitive tables, and deeply nested `>\t` blockquotes MUST all run in O(n) time.
		tLin37 := time.Now()
		var wideYAML strings.Builder
		wideYAML.WriteString("---\nid: doc-wide-yaml\nnote: >-\n  ")
		for c := 0; c < 1500; c++ {
			wideYAML.WriteString("| Password ")
		}
		wideYAML.WriteString("|\n  ")
		for c := 0; c < 1500; c++ {
			wideYAML.WriteString("| --- ")
		}
		wideYAML.WriteString("|\n  ")
		for c := 0; c < 1500; c++ {
			wideYAML.WriteString("| SameSecret115 ")
		}
		wideYAML.WriteString("|\n---\nBody.\n")
		feWY, err := extract.ExtractBytes("docs/wide-yaml.md", []byte(wideYAML.String()))
		if err != nil {
			t.Fatalf("ExtractBytes wide-yaml: %v", err)
		}
		if noteStr, ok := feWY.Frontmatter["note"].(string); !ok || strings.Contains(noteStr, "SameSecret115") {
			t.Fatalf("SameSecret115 leaked in wide-yaml Frontmatter")
		}
		var wideAdj strings.Builder
		wideAdj.WriteString("| Password ")
		for c := 0; c < 2000; c++ {
			wideAdj.WriteString("| Col ")
		}
		wideAdj.WriteString("|\n| --- ")
		for c := 0; c < 2000; c++ {
			wideAdj.WriteString("| --- ")
		}
		wideAdj.WriteString("|\n")
		for r := 0; r < 400; r++ {
			wideAdj.WriteString("| Password | Secret116 |\n| --- | --- |\n")
		}
		feWA, err := extract.ExtractBytes("docs/wide-adj.md", []byte(wideAdj.String()))
		if err != nil {
			t.Fatalf("ExtractBytes wide-adj: %v", err)
		}
		for _, p := range feWA.Passages {
			if strings.Contains(p.Text, "Secret116") {
				t.Fatalf("Secret116 leaked in wide-adj test")
			}
		}
		deepTabQuote := strings.Repeat(">\t", 20000) + "~~~"
		if _, err := extract.ExtractBytes("docs/deep-tab-quote.md", []byte(deepTabQuote)); err != nil {
			t.Fatalf("ExtractBytes deep-tab-quote: %v", err)
		}
		// Sol Tur-38 P1-3, P1-4, P1-5: balanced '()' large link target (bitset memory), single-line
		// YAML sequence of '|' scalars (O(n) colCursor), and deeply nested `- ` list + item (O(n) TB memo).
		balParenHdr := "| [Password](" + strings.Repeat("()", 100000) + ") | User |\n| --- | --- |\n| BalSecret119 | a |\n"
		feBal, err := extract.ExtractBytes("docs/balanced-parens.md", []byte(balParenHdr))
		if err != nil {
			t.Fatalf("ExtractBytes balanced-parens: %v", err)
		}
		for _, p := range feBal.Passages {
			if strings.Contains(p.Text, "BalSecret119") {
				t.Fatalf("BalSecret119 leaked in balanced-parens test")
			}
		}
		var singleLineYAML strings.Builder
		singleLineYAML.WriteString("---\nid: doc-seq-pipes\nnote: [")
		for k := 0; k < 25000; k++ {
			if k > 0 {
				singleLineYAML.WriteByte(',')
			}
			singleLineYAML.WriteString("'|'")
		}
		singleLineYAML.WriteString("]\n---\nBody.\n")
		if _, err := extract.ExtractBytes("docs/seq-pipes.md", []byte(singleLineYAML.String())); err != nil {
			t.Fatalf("ExtractBytes seq-pipes: %v", err)
		}
		deepListItem := strings.Repeat("- ", 20000) + "item\n"
		if _, err := extract.ExtractBytes("docs/deep-list-item.md", []byte(deepListItem)); err != nil {
			t.Fatalf("ExtractBytes deep-list-item: %v", err)
		}
		lin37Cap := 6 * time.Second
		if raceDetectorEnabled {
			lin37Cap = 30 * time.Second
		}
		if elapsed := time.Since(tLin37); elapsed > lin37Cap {
			t.Fatalf("wide/deep linear tests took %v (expected < %v)", elapsed, lin37Cap)
		}
		var yb strings.Builder
		yb.WriteString("---\nid: doc-linear-yaml\nnote: \"User | Password\n  --- | ---\n  admin | ")
		for k := 0; k < 40000; k++ {
			yb.WriteString("a\\\n  ")
		}
		yb.WriteString("LinearYAMLSecret108\"\n---\nBody.\n")
		feLin2, err := extract.ExtractBytes("docs/linear-yaml.md", []byte(yb.String()))
		if err != nil {
			t.Fatalf("ExtractBytes linear-yaml: %v", err)
		}
		if noteStr, ok := feLin2.Frontmatter["note"].(string); !ok || strings.Contains(noteStr, "LinearYAMLSecret108") {
			t.Fatalf("LinearYAMLSecret108 leaked in linear-yaml Frontmatter")
		}
		largeCap := 6 * time.Second
		if raceDetectorEnabled {
			largeCap = 60 * time.Second
		}
		if elapsed := time.Since(tStart); elapsed > largeCap {
			t.Fatalf("large-input linear extraction took %v (expected < %v)", elapsed, largeCap)
		}
	})

	t.Run("Tur39HardeningAndLinearity", func(t *testing.T) {
		// 1. Prefix-ordered YAML table secrets: shorter token `abc` listed before `abcdef` must
		// NOT leave trailing suffix `def` exposed in Frontmatter or Claims.
		prefixMD := "---\nid: doc-prefix-tok\nnote: >\n  User | Password\n  --- | ---\n  a | abc\n  b | abcdef\n---\nBody.\n"
		fePref, err := extract.ExtractBytes("docs/prefix-tok.md", []byte(prefixMD))
		if err != nil {
			t.Fatalf("ExtractBytes prefix-tok: %v", err)
		}
		notePref, _ := fePref.Frontmatter["note"].(string)
		if strings.Contains(notePref, "abc") || strings.Contains(notePref, "def") {
			t.Fatalf("prefix secret suffix leaked in YAML note: %q", notePref)
		}
		for _, c := range fePref.Claims {
			if strings.Contains(c.ValueRaw, "abc") || strings.Contains(c.ValueRaw, "def") {
				t.Fatalf("prefix secret suffix leaked in Claim: %+v", c)
			}
		}

		// 2. Standalone autolinks (<https://...> and <user@example.com>) must NOT open a
		// Type-7 HTML block or suppress immediately following headings/tables.
		autoMD := "<https://example.com>\n# Real Heading\n| Service | Timeout |\n| --- | --- |\n| api | 460 ms |\n\n<user@example.com>\n# Second Heading\n| Service | Timeout |\n| --- | --- |\n| web | 520 ms |\n"
		feAuto, err := extract.ExtractBytes("docs/autolinks.md", []byte(autoMD))
		if err != nil {
			t.Fatalf("ExtractBytes autolinks: %v", err)
		}
		var saw460, saw520, sawHead1, sawHead2 bool
		for _, c := range feAuto.Claims {
			if c.ValueRaw == "460" && c.UnitRaw == "ms" {
				saw460 = true
			}
			if c.ValueRaw == "520" && c.UnitRaw == "ms" {
				saw520 = true
			}
		}
		for _, p := range feAuto.Passages {
			if p.HeadingPath == "Real Heading" {
				sawHead1 = true
			}
			if p.HeadingPath == "Second Heading" {
				sawHead2 = true
			}
		}
		if !saw460 || !saw520 || !sawHead1 || !sawHead2 {
			t.Fatalf("autolink falsely suppressed following heading/table claims: saw460=%v saw520=%v sawHead1=%v sawHead2=%v claims=%+v passages=%+v", saw460, saw520, sawHead1, sawHead2, feAuto.Claims, feAuto.Passages)
		}

		// 3. Nested `- > - - -` must recognize the inner `- - -` as a CommonMark 4.1 thematic break
		// inside the blockquote instead of misparsing it as nested list items.
		innerTBMD := "- > - - -\n  >     | Service | Timeout |\n  >     | --- | --- |\n  >     | api | 999 ms |\n"
		feTB, err := extract.ExtractBytes("docs/inner-tb.md", []byte(innerTBMD))
		if err != nil {
			t.Fatalf("ExtractBytes inner-tb: %v", err)
		}
		if len(feTB.Claims) != 0 {
			t.Fatalf("expected 0 claims inside indented code after inner thematic break `- > - - -`, got %+v", feTB.Claims)
		}

		// 4. Top-level YAML mapping keys containing secrets must be excluded from Frontmatter.
		secretKeyMD := "---\nid: doc-secret-key\nghp_1234567890abcdef1234567890abcdef1234: ok\nsafe_key: 42\n---\nBody.\n"
		feSK, err := extract.ExtractBytes("docs/secret-key.md", []byte(secretKeyMD))
		if err != nil {
			t.Fatalf("ExtractBytes secret-key: %v", err)
		}
		for k := range feSK.Frontmatter {
			if strings.Contains(k, "ghp_") {
				t.Fatalf("top-level secret YAML key leaked in Frontmatter: %q", k)
			}
		}
		if feSK.Frontmatter["safe_key"] != 42 {
			t.Fatalf("expected safe_key=42 preserved, got %#v", feSK.Frontmatter["safe_key"])
		}

		// 5. Deeply nested links (5+ levels) + single-pass stack bounded memory & O(n) latency.
		deepLinkMD := "| [[[[[Password](1)](2)](3)](4)](5) | User |\n| --- | --- |\n| DeepNestSecret120 | a |\n"
		feDL, err := extract.ExtractBytes("docs/deep-nested-link.md", []byte(deepLinkMD))
		if err != nil {
			t.Fatalf("ExtractBytes deep-nested-link: %v", err)
		}
		for _, p := range feDL.Passages {
			if strings.Contains(p.Text, "DeepNestSecret120") {
				t.Fatalf("DeepNestSecret120 leaked in 5-level nested link header")
			}
		}

		// 6. Linear O(n) bounds: nested bracket/paren headers, indented YAML plain flow array,
		// nested list + wide space continuation, and long heading + many-row table.
		tLin39 := time.Now()
		nestedUnclosed := "| " + strings.Repeat("[", 50000) + strings.Repeat("](", 50000) + " | User |\n| --- | --- |\n| ok | a |\n"
		if _, err := extract.ExtractBytes("docs/nested-unclosed-br.md", []byte(nestedUnclosed)); err != nil {
			t.Fatalf("ExtractBytes nested-unclosed-br: %v", err)
		}
		nestedMatched := "| " + strings.Repeat("[", 50000) + "Password" + strings.Repeat("](x)", 50000) + " | User |\n| --- | --- |\n| NestedMatchSecret121 | a |\n"
		feNM, err := extract.ExtractBytes("docs/nested-matched-br.md", []byte(nestedMatched))
		if err != nil {
			t.Fatalf("ExtractBytes nested-matched-br: %v", err)
		}
		for _, p := range feNM.Passages {
			if strings.Contains(p.Text, "NestedMatchSecret121") {
				t.Fatalf("NestedMatchSecret121 leaked in nested-matched-br")
			}
		}
		var plainFlow strings.Builder
		plainFlow.WriteString("---\n" + strings.Repeat(" ", 8000) + "note: [")
		for k := 0; k < 15000; k++ {
			if k > 0 {
				plainFlow.WriteByte(',')
			}
			plainFlow.WriteString("a|b|c|d|e")
		}
		plainFlow.WriteString("]\n---\nBody.\n")
		if _, err := extract.ExtractBytes("docs/plain-flow-indent.md", []byte(plainFlow.String())); err != nil {
			t.Fatalf("ExtractBytes plain-flow-indent: %v", err)
		}
		nestedListCont := strings.Repeat("- ", 10000) + "x\n" + strings.Repeat(" ", 20000) + "y\n" + strings.Repeat(" ", 20000) + "\n"
		if _, err := extract.ExtractBytes("docs/nested-list-cont.md", []byte(nestedListCont)); err != nil {
			t.Fatalf("ExtractBytes nested-list-cont: %v", err)
		}
		var longHeadTable strings.Builder
		longHeadTable.WriteString("# " + strings.Repeat("H", 50000) + "\n\n| Service | Timeout |\n| --- | --- |\n")
		for k := 0; k < 2000; k++ {
			longHeadTable.WriteString("| api | 10 ms |\n")
		}
		if _, err := extract.ExtractBytes("docs/long-head-table.md", []byte(longHeadTable.String())); err != nil {
			t.Fatalf("ExtractBytes long-head-table: %v", err)
		}
		lin39Cap := 6 * time.Second
		if raceDetectorEnabled {
			lin39Cap = 45 * time.Second
		}
		if elapsed := time.Since(tLin39); elapsed > lin39Cap {
			t.Fatalf("Tur-39 linear stress suite took %v (expected < %v)", elapsed, lin39Cap)
		}
	})

	t.Run("Tur40OverlapsNBSPFlowAndBlankLists", func(t *testing.T) {
		// 1. Overlapping YAML table tokens (`xab` + `abcdef` overlapping in `xabcdef`, and
		// `abc` + `bcdef` overlapping in `abcdef`) must mask the full interval union with zero leftover suffix.
		overlapMD := "---\nid: doc-overlap-tok\nnote: >\n  User | Password\n  --- | ---\n  a | xab\n  b | abcdef\n  c | xabcdef\n---\nBody.\n"
		feOv, err := extract.ExtractBytes("docs/overlap-tok.md", []byte(overlapMD))
		if err != nil {
			t.Fatalf("ExtractBytes overlap-tok: %v", err)
		}
		noteOv, _ := feOv.Frontmatter["note"].(string)
		for _, leaked := range []string{"xab", "abc", "def", "cdef"} {
			if strings.Contains(noteOv, leaked) {
				t.Fatalf("overlapping secret fragment %q leaked in YAML note: %q", leaked, noteOv)
			}
		}

		// 2. Type-7 opening tag followed by NBSP (\u00a0) is NOT a valid CommonMark 4.6 Type-7 HTML block
		// and must NOT suppress immediately following headings or tables.
		nbspMD := "<span>\u00a0\n# NBSP Heading\n| Service | Timeout |\n| --- | --- |\n| api | 610 ms |\n"
		feNBSP, err := extract.ExtractBytes("docs/nbsp-type7.md", []byte(nbspMD))
		if err != nil {
			t.Fatalf("ExtractBytes nbsp-type7: %v", err)
		}
		var saw610, sawNBSPHead bool
		for _, c := range feNBSP.Claims {
			if c.ValueRaw == "610" && c.UnitRaw == "ms" {
				saw610 = true
			}
		}
		for _, p := range feNBSP.Passages {
			if p.HeadingPath == "NBSP Heading" {
				sawNBSPHead = true
			}
		}
		if !saw610 || !sawNBSPHead {
			t.Fatalf("NBSP trailing char on <span> falsely opened Type-7 block: saw610=%v sawNBSPHead=%v claims=%+v passages=%+v", saw610, sawNBSPHead, feNBSP.Claims, feNBSP.Passages)
		}

		// 3. Multiline plain YAML tables inside flow sequences (valid YAML without leading `|`
		// indicator), including trailing long flow items, zero-indent flow lines, `&anchor` and
		// `!!str` node properties, and anchored quoted/folded block scalars, must parse cleanly
		// and redact all sensitive cells.
		flowPlainMD := "---\n" +
			"id: doc-flow-plain-table\n" +
			"note: [User | Password\n  --- | ---\n  admin | FlowPlainSecret122, " + strings.Repeat("next_flow_item_", 20) + "]\n" +
			"zero_indent: [User | Password\n:--- | ---\nroot | ZeroIndentSecret123]\n" +
			"anchored: [&a User | Password\n  --- | ---\n  admin | DeskLamp, next]\n" +
			"tagged: [!!str &b User | Password\n  --- | ---\n  admin | TaggedSecret124, next]\n" +
			"quoted_anchor: &c !!str \"User | Password\n  --- | ---\n  admin | QuotedAnchorSecret125\"\n" +
			"single_tagged: !!str 'User | Password\n  --- | ---\n  admin | SingleTagSecret127'\n" +
			"folded_anchor:\n  &d !!str >\n  User | Password\n  --- | ---\n  admin | FoldedAnchorSecret126\n" +
			"---\nBody.\n"
		feFP, err := extract.ExtractBytes("docs/flow-plain-table.md", []byte(flowPlainMD))
		if err != nil {
			t.Fatalf("ExtractBytes flow-plain-table: %v", err)
		}
		if feFP.Frontmatter["id"] != "doc-flow-plain-table" {
			t.Fatalf("expected valid YAML frontmatter to parse, got %#v", feFP.Frontmatter)
		}
		for _, field := range []string{"note", "zero_indent", "anchored", "tagged", "quoted_anchor", "single_tagged", "folded_anchor"} {
			v, ok := feFP.Frontmatter[field]
			if !ok {
				t.Fatalf("expected Frontmatter[%q] to be parsed, got %#v", field, feFP.Frontmatter)
			}
			s := fmt.Sprint(v)
			if !strings.Contains(s, "[REDACTED]") {
				t.Fatalf("expected Frontmatter[%q] to contain [REDACTED], got %q", field, s)
			}
		}
		fmStr := fmt.Sprint(feFP.Frontmatter)
		for _, leaked := range []string{
			"FlowPlainSecret122",
			"ZeroIndentSecret123",
			"DeskLamp",
			"TaggedSecret124",
			"QuotedAnchorSecret125",
			"FoldedAnchorSecret126",
			"SingleTagSecret127",
		} {
			if strings.Contains(fmStr, leaked) {
				t.Fatalf("YAML table secret %q leaked in Frontmatter: %s", leaked, fmStr)
			}
		}

		// 4. Nested explicit-indent block scalars (`>2-`, including compact `- note: >2-` and
		// explicit mapping `? outer` / `: note: >2-`) with a short (<3 char) password cell `42`
		// must stop strictly at `parentKeyIndent + 2` and `n.Value` end, NEVER absorbing trailing
		// sibling-indented YAML comments.
		nestedExplicitMD := "---\nid: doc-nested-explicit\nouter:\n  note:\n    >2-\n      User | Password\n      --- | ---\n      admin | 42\n\n  # password: DeskLamp\nitems:\n  - note: >2-\n      User | Password\n      --- | ---\n      admin | 42\n\n    # password: CompactSecret\n? explicit_outer\n: note: >2-\n    User | Password\n    --- | ---\n    admin | 42\n\n  # DeskLamp\n---\nBody.\n"
		feNE, err := extract.ExtractBytes("docs/nested-explicit.md", []byte(nestedExplicitMD))
		if err != nil {
			t.Fatalf("ExtractBytes nested-explicit: %v", err)
		}
		outerMap, ok := feNE.Frontmatter["outer"].(map[string]any)
		if !ok {
			t.Fatalf("expected outer map in Frontmatter, got %#v", feNE.Frontmatter)
		}
		nestedNote, _ := outerMap["note"].(string)
		if !strings.Contains(nestedNote, "[REDACTED]") || strings.Contains(nestedNote, "42") || strings.Contains(nestedNote, "DeskLamp") || strings.Contains(nestedNote, "#") {
			t.Fatalf("nested explicit-indent block scalar leaked short secret or trailing YAML comment: %q", nestedNote)
		}
		itemsSeq, ok := feNE.Frontmatter["items"].([]any)
		if !ok || len(itemsSeq) != 1 {
			t.Fatalf("expected 1 compact item in Frontmatter, got %#v", feNE.Frontmatter["items"])
		}
		itemMap, _ := itemsSeq[0].(map[string]any)
		compactNote, _ := itemMap["note"].(string)
		if !strings.Contains(compactNote, "[REDACTED]") || strings.Contains(compactNote, "42") || strings.Contains(compactNote, "CompactSecret") || strings.Contains(compactNote, "#") {
			t.Fatalf("compact sequence explicit-indent block scalar leaked short secret or trailing YAML comment: %q", compactNote)
		}
		explicitOuter, ok := feNE.Frontmatter["explicit_outer"].(map[string]any)
		if !ok {
			t.Fatalf("expected explicit_outer map in Frontmatter, got %#v", feNE.Frontmatter)
		}
		explicitNote, _ := explicitOuter["note"].(string)
		if !strings.Contains(explicitNote, "[REDACTED]") || strings.Contains(explicitNote, "42") || strings.Contains(explicitNote, "DeskLamp") || strings.Contains(explicitNote, "#") {
			t.Fatalf("explicit mapping `? outer` / `: note: >2-` leaked short secret or trailing YAML comment: %q", explicitNote)
		}

		// 5. Deeply nested list stack (D=10,000) followed by B=10,000 consecutive blank lines
		// must execute in O(D + B) time via quoteIdxs jump rather than O(D * B).
		tLin40 := time.Now()
		deepBlankLists := strings.Repeat("- ", 10000) + "x\n" + strings.Repeat("\n", 10000) + "after\n"
		if _, err := extract.ExtractBytes("docs/deep-blank-lists.md", []byte(deepBlankLists)); err != nil {
			t.Fatalf("ExtractBytes deep-blank-lists: %v", err)
		}
		lin40Cap := 4 * time.Second
		if raceDetectorEnabled {
			lin40Cap = 20 * time.Second
		}
		if elapsed := time.Since(tLin40); elapsed > lin40Cap {
			t.Fatalf("deep nested lists + 10k blank lines took %v (expected < %v)", elapsed, lin40Cap)
		}

		// 6. Astra P1-21A & P1-22A: HTML-wrapped, HTML-comment, or malformed template cells
		// (`<code>42</code>`, `42<!--xxxx-->`, `<code>xxxx</code>`, `{{xxxx}}42`, `<b>DeskLamp</b>`,
		// `{{x}}DeskLamp`) in sensitive columns MUST be redacted in both passages and claims, while
		// genuine placeholders (`<your-password>`, `{{ API_KEY }}`) remain allowed.
		htmlCellMD := "| User | Password |\n| --- | --- |\n| admin | <code>42</code> |\n| bob | <b>DeskLamp</b> |\n| carol | {{x}}DeskLamp |\n| dave | <your-password> |\n| eve | 42<!--xxxx--> |\n| frank | <code>xxxx</code> |\n| grace | {{xxxx}}42 |\n"
		feHC, err := extract.ExtractBytes("docs/html-pass-cell.md", []byte(htmlCellMD))
		if err != nil {
			t.Fatalf("ExtractBytes html-pass-cell: %v", err)
		}
		var sawPlaceholder bool
		for _, p := range feHC.Passages {
			for _, leaked := range []string{"<code>42</code>", "42", "DeskLamp", "<!--xxxx-->", "<code>xxxx</code>", "{{xxxx}}"} {
				if strings.Contains(p.Text, leaked) {
					t.Fatalf("HTML/template password cell %q leaked in passage: %q", leaked, p.Text)
				}
			}
			if strings.Contains(p.Text, "<your-password>") {
				sawPlaceholder = true
			}
		}
		if !sawPlaceholder {
			t.Fatalf("expected legitimate placeholder <your-password> to be preserved in passage")
		}
		for _, c := range feHC.Claims {
			if strings.Contains(c.ValueRaw, "42") || strings.Contains(c.ValueRaw, "DeskLamp") {
				t.Fatalf("HTML/template password cell leaked in Claim: %+v", c)
			}
		}

		// 7. Claude Opus Delta P1: strict O(N) runtime gate on N=4000 pathological unclosed
		// Rust raw placeholder lines, distinct `#`-count Rust openers, non-standalone unclosed
		// quotes, and nested YAML placeholder blocks (all must finish in < 1s total).
		rustLines := make([]string, 4000)
		rustDistinct := make([]string, 4000)
		proseUnclosed := make([]string, 4000)
		yamlLines := make([]string, 4000)
		hashCommentLines := make([]string, 4000)
		for i := 0; i < 4000; i++ {
			rustLines[i] = `password = r#" example`
			rustDistinct[i] = `password = r` + strings.Repeat("#", (i%32)+1) + `" example`
			proseUnclosed[i] = `prose password = " real_unclosed_token`
			yamlLines[i] = strings.Repeat(" ", i%200) + `password: | # example`
			hashCommentLines[i] = `# password:`
		}
		// Tur-43-C: exact interleaved comment-block DoS reproducer (2x4000 lines across `# os.getenv(` + `# password:`).
		interleavedEnvLines := make([]string, 0, 8005)
		interleavedEnvLines = append(interleavedEnvLines, "import os", "os.getenv(")
		for i := 0; i < 4000; i++ {
			interleavedEnvLines = append(interleavedEnvLines, "# os.getenv(")
		}
		interleavedEnvLines = append(interleavedEnvLines, `key="DB_PASS",`)
		for i := 0; i < 4000; i++ {
			interleavedEnvLines = append(interleavedEnvLines, "# password:")
		}
		interleavedEnvLines = append(interleavedEnvLines, "default=None)")
		// Tur-44-C: closed bodyHasSec=true multiline literal under non-sensitive key="MODE" across 4000 comment calls.
		closedBodySecEnvLines := make([]string, 0, 8005)
		closedBodySecEnvLines = append(closedBodySecEnvLines, "import os", "os.getenv(")
		for i := 0; i < 4000; i++ {
			closedBodySecEnvLines = append(closedBodySecEnvLines, "# os.getenv(")
		}
		closedBodySecEnvLines = append(closedBodySecEnvLines, `key="MODE", default="""`)
		for i := 0; i < 4000; i++ {
			closedBodySecEnvLines = append(closedBodySecEnvLines, "x")
		}
		closedBodySecEnvLines = append(closedBodySecEnvLines, `""")`)
		// Bonus: 4000 distinct r#+" openers under non-sensitive key with trailing secret line.
		distinctRustNonSensLines := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			distinctRustNonSensLines = append(distinctRustNonSensLines, `os.getenv("MODE", r`+strings.Repeat("#", (i%32)+1)+`"`)
		}
		distinctRustNonSensLines = append(distinctRustNonSensLines, "x")
		// Tur-45-C: 4000 distinct 2-line closed `"""` literals (previously Θ(N²) slice re-copying).
		distinctClosed4000 := make([]string, 0, 8000)
		for i := 0; i < 4000; i++ {
			distinctClosed4000 = append(distinctClosed4000, `password = """example`, `"""`)
		}
		// Bonus: 4000 distinct Rust r#+" openers with interleaved `"#` closers (`O(N log N)` segment tree).
		distinctRustMixed := make([]string, 0, 4002)
		for i := 0; i < 4000; i++ {
			distinctRustMixed = append(distinctRustMixed, `os.getenv("MODE", r`+strings.Repeat("#", (i%64)+2)+`"`)
		}
		distinctRustMixed = append(distinctRustMixed, `"#`, "x")
		// Tur-46-C: 4000 Rust openers sharing ONE 64KB closing line (previously Θ(N*L) re-scanning).
		rustSharedLongClose := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			rustSharedLongClose = append(rustSharedLongClose, `os.getenv("MODE", r`+strings.Repeat("#", (i%64)+1)+`"`)
		}
		rustSharedLongClose = append(rustSharedLongClose, strings.Repeat("a", 65536)+`"`+strings.Repeat("#", 64))
		// Tur-47-C: 4000 Rust openers sharing ONE closing line followed by 64KB trailing whitespace + expression tail.
		rustSharedLongWS := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			rustSharedLongWS = append(rustSharedLongWS, `os.getenv("MODE", r#"`)
		}
		rustSharedLongWS = append(rustSharedLongWS, `"#`+strings.Repeat(" ", 65536)+`+ x`+strings.Repeat(" + x", 4096)+`)`)
		// Tur-48-C: 4000 Rust openers sharing ONE closing line followed by `+ "<64KB>"`.
		rustSharedLongConcat := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			rustSharedLongConcat = append(rustSharedLongConcat, `os.getenv("MODE", r#"`)
		}
		rustSharedLongConcat = append(rustSharedLongConcat, `"# + "`+strings.Repeat("a", 65536)+`")`)
		// Tur-49-C: 4000 commented `# os.getenv("MODE", "x"` jumping across comments to a shared 64KB `+ "..."`.
		commentSharedConcat := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			commentSharedConcat = append(commentSharedConcat, `# os.getenv("MODE", "x"`)
		}
		commentSharedConcat = append(commentSharedConcat, `+ "`+strings.Repeat("a", 65536)+`")`)
		// Tur-49-D: 4000 unclosed `os.getenv("MODE".join(` (previously Θ(N²) depth cache blowup).
		unclosedJoin4000 := make([]string, 4000)
		for i := 0; i < 4000; i++ {
			unclosedJoin4000[i] = `os.getenv("MODE".join(`
		}
		// Tur-50-C: 4000 commented `# os.getenv("MODE", "x" +` lines sharing one 64KB string literal.
		commentPlusSharedConcat := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			commentPlusSharedConcat = append(commentPlusSharedConcat, `# os.getenv("MODE", "x" +`)
		}
		commentPlusSharedConcat = append(commentPlusSharedConcat, `"`+strings.Repeat("a", 65536)+`")`)
		// Tur-50-D: 2000 unclosed `os.getenv("MODE".join(` on a SINGLE line (previously Θ(N²) via LastIndexAny).
		sameLineJoin2000 := []string{strings.Repeat(`os.getenv("MODE".join(`, 2000)}
		// Tur-51-C: 4000 commented `# os.getenv("MODE",` sharing ONE 64KB 2nd arg literal.
		commentShared2ndArg := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			commentShared2ndArg = append(commentShared2ndArg, `# os.getenv("MODE",`)
		}
		commentShared2ndArg = append(commentShared2ndArg, `"`+strings.Repeat("a", 65536)+`")`)
		// Tur-51-D: 2000 same-line unclosed `os.getenv("DB_PASS".join(` exercising single-line memo path.
		sameLineSensJoin2000 := []string{strings.Repeat(`os.getenv("DB_PASS".join(`, 2000)}
		// Tur-52-3: 4000 commented `# os.getenv(` sharing ONE multiline literal with a 64KB first-line tail.
		shared64KBTail := make([]string, 0, 4003)
		for i := 0; i < 4000; i++ {
			shared64KBTail = append(shared64KBTail, `# os.getenv("MODE",`)
		}
		shared64KBTail = append(shared64KBTail, `"""`+strings.Repeat(" ", 65536), `x`, `""")`)
		// Tur-52-4: 2000 nested `os.getenv("DB_PASS",` on a single line (unquoted arg scanner).
		sameLineNested2000 := []string{strings.Repeat(`os.getenv("DB_PASS", `, 2000)}
		// Tur-53-C: 4000 commented `# os.getenv("MODE",` (and `default=`) sharing ONE 64KB unquoted 2nd arg.
		shared64KBUnquoted := make([]string, 0, 4001)
		shared64KBUnquotedKw := make([]string, 0, 4001)
		for i := 0; i < 4000; i++ {
			shared64KBUnquoted = append(shared64KBUnquoted, `# os.getenv("MODE",`)
			shared64KBUnquotedKw = append(shared64KBUnquotedKw, `# os.getenv("MODE", default=`)
		}
		shared64KBUnquoted = append(shared64KBUnquoted, strings.Repeat("a", 65536)+`)`)
		shared64KBUnquotedKw = append(shared64KBUnquotedKw, strings.Repeat("a", 65536)+`)`)
		// Tur-53-D: 2000 nested unclosed `os.getenv("DB_PASS", ` followed by 65536 trailing spaces on ONE line.
		sameLineNestedWS2000 := []string{strings.Repeat(`os.getenv("DB_PASS", `, 2000) + strings.Repeat(" ", 65536)}
		// Tur-54-D: 4000 overlapping `'os.getenv("MODE", "x" #)'` lines exercising reverse suffix memoization.
		overlappingConcat4000 := make([]string, 0, 4000)
		for i := 0; i < 4000; i++ {
			overlappingConcat4000 = append(overlappingConcat4000, `'os.getenv("MODE", "x" #)'`)
		}
		// Tur-55-A: deeply nested YAML sequence line (`- ` x 32768 + `"note": |`) must stay strictly O(L).
		nestedYAMLSeq32K := []string{
			strings.Repeat("- ", 32768) + `"note": |`,
			strings.Repeat(" ", 65538) + `[`,
			"password:\n",
		}
		for _, tc := range []struct {
			name  string
			lines []string
		}{
			{"rust_unclosed_placeholder_4000", rustLines},
			{"rust_distinct_hashes_4000", rustDistinct},
			{"prose_unclosed_quote_4000", proseUnclosed},
			{"yaml_nested_placeholder_4000", yamlLines},
			{"hash_password_comments_4000", hashCommentLines},
			{"tur43c_interleaved_env_comments_8004", interleavedEnvLines},
			{"tur44c_closed_secret_body_non_sens_8004", closedBodySecEnvLines},
			{"tur44c_distinct_rust_non_sens_4001", distinctRustNonSensLines},
			{"tur45c_distinct_closed_4000", distinctClosed4000},
			{"tur45c_distinct_rust_mixed_4002", distinctRustMixed},
			{"tur46c_rust_shared_64kb_close_4001", rustSharedLongClose},
			{"tur47c_rust_shared_64kb_ws_tail_4001", rustSharedLongWS},
			{"tur48c_rust_shared_64kb_concat_4001", rustSharedLongConcat},
			{"tur49c_comment_shared_64kb_concat_4001", commentSharedConcat},
			{"tur49d_unclosed_join_4000", unclosedJoin4000},
			{"tur50c_comment_plus_shared_64kb_4001", commentPlusSharedConcat},
			{"tur50d_same_line_unclosed_join_2000", sameLineJoin2000},
			{"tur51c_comment_shared_64kb_2nd_arg_4001", commentShared2ndArg},
			{"tur51d_same_line_sens_join_2000", sameLineSensJoin2000},
			{"tur52_shared_64kb_ml_tail_4003", shared64KBTail},
			{"tur52_same_line_nested_unquoted_2000", sameLineNested2000},
			{"tur53c_shared_64kb_unquoted_4001", shared64KBUnquoted},
			{"tur53c_shared_64kb_unquoted_kw_4001", shared64KBUnquotedKw},
			{"tur53d_same_line_nested_ws_2000", sameLineNestedWS2000},
			{"tur54d_overlapping_concat_4000", overlappingConcat4000},
			{"tur55a_nested_yaml_seq_32k", nestedYAMLSeq32K},
		} {
			tCase := time.Now()
			_ = extract.SanitizeLines(tc.lines)
			dur := time.Since(tCase)
			t.Logf("Claude Opus P1 O(N) %s: %v", tc.name, dur)
			tCaseCap := 4 * time.Second
			if raceDetectorEnabled {
				// The detector costs 15-25x here and varies by runner (10s to 26s for the same input).
				// The 4s cap in normal builds is the speed gate; this one only catches runaway growth.
				tCaseCap = 60 * time.Second
			}
			if dur > tCaseCap {
				t.Fatalf("Claude Opus P1 O(N) gate: %s took %v (expected < %v)", tc.name, dur, tCaseCap)
			}
		}
		// Verify soundness: a real secret at the end of a 4000-line Rust or nested YAML file is STILL caught.
		rustWithTailSec := append(append([]string(nil), rustLines[:3999]...), `password = r#" 643921`)
		resTail := extract.SanitizeLines(rustWithTailSec)
		if resTail[3999] != "[REDACTED]" {
			t.Fatalf("expected trailing real secret after 3999 placeholder lines to be redacted, got %q", resTail[3999])
		}
		yamlWithTailSec := append(append([]string(nil), yamlLines[:199]...), strings.Repeat(" ", 200)+`643921`)
		resYAML := extract.SanitizeLines(yamlWithTailSec)
		if resYAML[199] != "[REDACTED]" {
			t.Fatalf("expected nested YAML secret at line 200 to be redacted, got %q", resYAML[199])
		}
	})
}
