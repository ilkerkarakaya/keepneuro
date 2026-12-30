package main

import (
	"encoding/json"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
)

func TestCheckStrictTableScenarios(t *testing.T) {
	const scenarios = `| Parça | Modül | Güç |
| --- | --- | --- |
| Sürücü | 2 | 48 W |
| Sürücü | 4 | 96 W |
| Sürücü | 6 | 144 W |
`
	t.Run("scenario differences stay visible", func(t *testing.T) {
		p := reviewProject(t)
		p.write("catalog.md", scenarios)
		p.command(0, "init", "--harness", "none")
		var report consistency.CheckReport
		out := p.command(0, "check", "--strict", "--json")
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		if report.StrictExitNonZero || len(report.Findings) != 4 {
			t.Fatalf("want four non-blocking differences, got %s", out)
		}
		for _, f := range report.Findings {
			if f.Rule != "numeric_unit" || f.Severity != "warning" ||
				f.EvidenceA.Path != "catalog.md" || f.EvidenceB.Path != "catalog.md" ||
				f.EvidenceA.LineStart == f.EvidenceB.LineStart {
				t.Fatalf("want a warning with distinct table rows, got %+v", f)
			}
		}
	})

	t.Run("spec matches only the first row", func(t *testing.T) {
		p := reviewProject(t)
		p.write("catalog.md", scenarios)
		p.write("spec.md", "| Parça | Güç |\n| --- | --- |\n| Sürücü | 0.048 kW |\n")
		p.command(0, "init", "--harness", "none")
		var report consistency.CheckReport
		out := p.command(1, "check", "--strict", "--changed", "spec.md", "--json")
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		for _, f := range report.Findings {
			if report.StrictExitNonZero && f.Rule == "numeric_unit" && f.Severity == "error" &&
				f.EvidenceA.Path == "catalog.md" && f.EvidenceA.LineStart > 3 &&
				f.EvidenceB.Path == "spec.md" && f.EvidenceB.LineStart == 3 {
				return
			}
		}
		t.Fatalf("missing cross-file error for a later scenario in %s", out)
	})

	t.Run("column order does not hide a conflict", func(t *testing.T) {
		p := reviewProject(t)
		p.write("catalog.md", `| Brand | Model | Modules | Voltage | Power |
| --- | --- | --- | --- | --- |
| Acme | Alpha | 2 | 24 V | 48 W |

Revised layout

| Brand | Model | Voltage | Modules | Power |
| --- | --- | --- | --- | --- |
| Acme | Alpha | 24 V | 2 | 96 W |
`)
		p.command(0, "init", "--harness", "none")
		var report consistency.CheckReport
		out := p.command(1, "check", "--strict", "--json")
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Findings) != 1 || report.Findings[0].Severity != "error" {
			t.Fatalf("want one error for the same scenario, got %s", out)
		}
	})

	t.Run("same product and scope disagree", func(t *testing.T) {
		p := reviewProject(t)
		p.write("catalog.md", `| Brand | Model | Scope | Power |
| --- | --- | --- | --- |
| Acme | Alpha | prod | 48 W |
| Acme | Beta | test | 96 W |
| Acme | Beta | prod | 96 W |
| Acme | Beta | production | 48 W |
`)
		p.command(0, "init", "--harness", "none")
		var report consistency.CheckReport
		out := p.command(1, "check", "--strict", "--json")
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		if !report.StrictExitNonZero || len(report.Findings) != 1 ||
			report.Findings[0].Severity != "error" || report.Findings[0].Scope != "prod" ||
			report.Findings[0].EvidenceA.LineStart != 5 || report.Findings[0].EvidenceB.LineStart != 6 {
			t.Fatalf("want one error for Beta in prod, got %s", out)
		}
	})
}
