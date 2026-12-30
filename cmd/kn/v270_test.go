package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

type cliProject struct {
	t    *testing.T
	root string
}

func reviewProject(t *testing.T) cliProject {
	t.Helper()
	t.Setenv("KEEPNEURO_STATE_DIR", testutil.TempDir(t))
	return cliProject{t, testutil.TempDir(t)}
}
func (p cliProject) command(want int, args ...string) string {
	p.t.Helper()
	var out, stderr bytes.Buffer
	if rc := run(append(args, "--root", p.root), nil, &out, &stderr); rc != want {
		p.t.Fatalf("%v: exit %d, want %d: %s %s", args, rc, want, out.String(), stderr.String())
	}
	return out.String()
}
func (p cliProject) write(rel, text string) {
	p.t.Helper()
	path := filepath.Join(p.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		p.t.Fatal(err)
	}
}
func (p cliProject) read(rel string) string {
	p.t.Helper()
	b, e := os.ReadFile(filepath.Join(p.root, rel))
	if e != nil {
		p.t.Fatal(e)
	}
	return string(b)
}
func TestRememberBeforeInit(t *testing.T) {
	p := reviewProject(t)
	p.command(1, "remember", "Project policy")
	if _, err := os.Stat(filepath.Join(p.root, ".brain")); !os.IsNotExist(err) {
		t.Fatal("remember left project files")
	}
	p.command(0, "init", "--harness", "none")
	p.command(0, "remember", "Project policy")
}
func TestConflictedMemoryIsNotEvidence(t *testing.T) {
	p := reviewProject(t)
	p.command(0, "init", "--harness", "none")
	p.command(0, "remember", "--kind", "rule", "Prefer CometStoreWidget for storage")
	const path = ".brain/memory/rules.md"
	original := p.read(path)
	check := func(want bool) {
		t.Helper()
		for _, strict := range []bool{false, true} {
			args := []string{"recall", "CometStoreWidget"}
			if strict {
				args = append(args, "--strict")
			}
			out := p.command(0, args...)
			if strings.Contains(out, "CometStoreWidget") != want {
				t.Errorf("strict=%v want visible=%v, got %q", strict, want, out)
			}
		}
	}
	check(true)
	bad := "<<<<<<< HEAD\n" + original + "||||||| base\nOld\n=======\nOther\n>>>>>>> topic\n"
	p.write(path, bad)
	check(false)
	p.command(0, "sync")
	check(false)
	p.command(1, "remember", "--kind", "rule", "Another policy")
	if p.read(path) != bad {
		t.Fatal("conflict overwritten")
	}
	p.write(path, original)
	p.command(0, "sync")
	check(true)
}
func TestStatusEvidenceHealth(t *testing.T) {
	p := reviewProject(t)
	p.write("policy.md", "Use CometStoreWidget\n")
	p.command(0, "init", "--harness", "none")
	p.command(0, "remember", "--evidence", "policy.md", "Storage policy")
	p.write("policy.md", "New policy\n")
	const invalid = ".brain/memory/decisions/broken.md"
	p.write(invalid, "---\nid: [\n---\nBad record\n")
	check := func(stale, broken int) {
		t.Helper()
		for _, cmd := range []string{"doctor", "status"} {
			var v struct {
				Healthy bool
				Stale   *int `json:"stale_records"`
				Broken  *int `json:"unreadable_records"`
			}
			out := p.command(0, cmd, "--json")
			if err := json.Unmarshal([]byte(out), &v); err != nil {
				t.Fatal(err)
			}
			if v.Healthy != (broken == 0) || v.Stale == nil || *v.Stale != stale || v.Broken == nil || *v.Broken != broken {
				t.Errorf("%s: want stale=%d broken=%d, got %s", cmd, stale, broken, out)
			}
		}
	}
	check(1, 1)
	if err := os.Remove(filepath.Join(p.root, invalid)); err != nil {
		t.Fatal(err)
	}
	check(1, 0)
	p.write("policy.md", "Use CometStoreWidget\r\n")
	p.command(0, "sync")
	check(0, 0)
}

func TestIngestPreservesManualEdit(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "batch"}[batch], func(t *testing.T) {
			p := reviewProject(t)
			p.write("policy.md", "Use OrionDatabase for billing\n")
			p.command(0, "init", "--harness", "none")
			var prep map[string]any
			if err := json.Unmarshal([]byte(p.command(0, "ingest", "policy.md", "--prepare")), &prep); err != nil {
				t.Fatal(err)
			}
			const target = ".brain/wiki/decision.md"
			const other = ".brain/wiki/new.md"
			item := func(rel string) map[string]any {
				return map[string]any{
					"kind": "wiki", "title": "Billing", "body": "Use OrionDatabase", "target_rel_path": rel,
					"evidence": []any{map[string]any{"path": "policy.md", "line_start": 1, "line_end": 1, "sha256": prep["source_sha"], "excerpt": "Use OrionDatabase"}}}
			}
			payload := filepath.Join(testutil.TempDir(t), "apply.json")
			save := func(v int, extra bool) {
				data := item(target)
				if batch {
					items := []any{data}
					if extra {
						items = append([]any{item(other)}, items...)
					}
					data = map[string]any{"items": items}
				}
				data["schema_version"] = v
				b, e := json.Marshal(data)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(payload, b, 0600); e != nil {
					t.Fatal(e)
				}
			}
			save(2, false)
			p.command(0, "ingest", "--apply", payload)
			original := p.read(target)
			edited := original + "Human correction\n"
			p.write(target, edited)
			save(2, true)
			p.command(1, "ingest", "--apply", payload)
			if p.read(target) != edited {
				t.Fatal("lost manual note")
			}
			if _, err := os.Stat(filepath.Join(p.root, other)); !os.IsNotExist(err) {
				t.Fatal("partially applied batch")
			}
			save(3, true)
			if batch {
				for _, v := range []any{2, 0, 4, nil} {
					part := item(other)
					part["schema_version"] = v
					raw, err := json.Marshal(map[string]any{"schema_version": 3, "items": []any{part}})
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(payload, raw, 0600); err != nil {
						t.Fatal(err)
					}
					p.command(1, "ingest", "--apply", payload)
					if _, err := os.Stat(filepath.Join(p.root, other)); !os.IsNotExist(err) {
						t.Fatalf("unexpected write for version %v", v)
					}
				}
				save(3, true)
			}
			p.command(1, "ingest", "--apply", payload, "--replace", other)
			dirs, err := filepath.Glob(filepath.Join(os.Getenv("KEEPNEURO_STATE_DIR"), "projects", "*"))
			if err != nil || len(dirs) != 1 {
				t.Fatal("missing metadata")
			}
			blocked := filepath.Join(dirs[0], "wiki-previous")
			if err := os.WriteFile(blocked, []byte("reserved"), 0600); err != nil {
				t.Fatal(err)
			}
			p.command(1, "ingest", "--apply", payload, "--replace", target)
			if p.read(target) != edited {
				t.Fatal("target changed without a writable backup location")
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			p.command(0, "ingest", "--apply", payload, "--replace", target)
			if p.read(target) != original || !strings.Contains(original, "generated_sha256:") {
				t.Fatal("missing generated page")
			}
			matches, _ := filepath.Glob(filepath.Join(os.Getenv("KEEPNEURO_STATE_DIR"), "projects", "*", "wiki-previous", "*.bak"))
			if len(matches) != 1 {
				t.Fatalf("expected one durable backup, got %v", matches)
			}
			got, e := os.ReadFile(matches[0])
			if e != nil || string(got) != edited {
				t.Fatal("cannot restore previous content")
			}
			p.command(0, "ingest", "--apply", payload)
			got, e = os.ReadFile(matches[0])
			if e != nil || string(got) != edited {
				t.Fatal("retry replaced prior backup")
			}
		})
	}
}
func TestSinglePrepareTruncation(t *testing.T) {
	p := reviewProject(t)
	p.write("short.md", "Small file\n")
	p.write("long.md", strings.Repeat("Değişmeyen uzun açıklama.\n", 3000))
	p.command(0, "init", "--harness", "none")
	for name, want := range map[string]bool{"short.md": false, "long.md": true} {
		var result map[string]any
		if err := json.Unmarshal([]byte(p.command(0, "ingest", name, "--prepare")), &result); err != nil {
			t.Fatal(err)
		}
		if result["truncated"] != want {
			t.Errorf("%s truncated=%v want %v", name, result["truncated"], want)
		}
	}
}

func TestWikiLabelAndBudgetReason(t *testing.T) {
	p := reviewProject(t)
	p.command(0, "init", "--harness", "none")
	p.write(".brain/wiki/billing.md", "# CometWidgetBilling\nCometWidgetBilling routes invoices.\n")
	p.command(0, "sync")
	out := p.command(0, "recall", "CometWidgetBilling", "--strict")
	if !strings.Contains(out, "summary") || !strings.Contains(out, "billing.md") {
		t.Errorf("expected summary label: %q", out)
	}
	out = p.command(0, "recall", "CometWidgetBilling", "--strict", "--budget", "16", "--json")
	if !strings.Contains(out, "budget_exhausted") {
		t.Errorf("wrong reason %s", out)
	}
}
func TestIndependentHelmChartValues(t *testing.T) {
	p := reviewProject(t)
	p.write("charts/orders/values.yaml", "server:\n  timeout: 30\n  replicas: 2\n")
	p.write("charts/billing/values.yaml", "server:\n  timeout: 60\n  replicas: 5\n")
	p.command(0, "init", "--harness", "none")
	p.command(0, "check", "--strict")
	p.write("charts/orders/additional.yaml", "server:\n  timeout: 60\n  replicas: 5\n")
	p.command(0, "sync")
	p.command(1, "check", "--strict")
}
