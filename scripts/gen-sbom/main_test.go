package main

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestGenerateSBOMFromCurrentTestBinary(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	raw1, err := generateSBOMWithMeta(exe, "2.5.0", runtime.GOOS, runtime.GOARCH, "deadbeef")
	if err != nil {
		t.Fatalf("generateSBOM: %v", err)
	}
	raw2, err := generateSBOMWithMeta(exe, "2.5.0", runtime.GOOS, runtime.GOARCH, "deadbeef")
	if err != nil {
		t.Fatalf("generateSBOM second run: %v", err)
	}
	if string(raw1) != string(raw2) {
		t.Fatalf("SBOM generation is not deterministic")
	}

	var bom cdxBOM
	if err := json.Unmarshal(raw1, &bom); err != nil {
		t.Fatalf("unmarshal SBOM: %v", err)
	}
	if bom.BOMFormat != "CycloneDX" || bom.SpecVersion != "1.5" || bom.Version != 1 {
		t.Fatalf("unexpected CycloneDX header: %+v", bom)
	}
	if bom.Metadata.Component.Name != "keepneuro" || bom.Metadata.Component.Version != "2.5.0" {
		t.Fatalf("unexpected root component: %+v", bom.Metadata.Component)
	}
	if !strings.HasPrefix(bom.Metadata.Component.PURL, "pkg:golang/") {
		t.Fatalf("invalid root purl: %q", bom.Metadata.Component.PURL)
	}
	if len(bom.Metadata.Component.Hashes) != 1 || bom.Metadata.Component.Hashes[0].Alg != "SHA-256" || len(bom.Metadata.Component.Hashes[0].Content) != 64 {
		t.Fatalf("expected 64-hex binary SHA-256 hash on root component, got %+v", bom.Metadata.Component.Hashes)
	}
	propMap := map[string]string{}
	for _, p := range bom.Metadata.Component.Properties {
		propMap[p.Name] = p.Value
	}
	if propMap["keepneuro:target_os"] != runtime.GOOS || propMap["keepneuro:target_arch"] != runtime.GOARCH || propMap["keepneuro:dependency_graph"] != "flat-buildinfo-inventory" {
		t.Fatalf("unexpected root properties: %+v", propMap)
	}
	wrongOS := "linux"
	if runtime.GOOS == "linux" {
		wrongOS = "darwin"
	}
	if _, err := generateSBOMWithMeta(exe, "2.5.0", wrongOS, runtime.GOARCH, "deadbeef"); err == nil {
		t.Fatalf("expected mismatched GOOS override %q to be rejected against binary %q", wrongOS, runtime.GOOS)
	}
	if len(bom.Dependencies) != len(bom.Components)+1 {
		t.Fatalf("expected %d dependency entries, got %d", len(bom.Components)+1, len(bom.Dependencies))
	}
	for i := 1; i < len(bom.Components); i++ {
		prev, cur := bom.Components[i-1], bom.Components[i]
		if prev.Name > cur.Name || (prev.Name == cur.Name && prev.Version > cur.Version) {
			t.Fatalf("components not sorted at index %d: %s@%s before %s@%s", i, prev.Name, prev.Version, cur.Name, cur.Version)
		}
	}
}
