package main

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type cdxBOM struct {
	BOMFormat    string          `json:"bomFormat"`
	SpecVersion  string          `json:"specVersion"`
	Version      int             `json:"version"`
	Metadata     cdxMetadata     `json:"metadata"`
	Components   []cdxComponent  `json:"components"`
	Dependencies []cdxDependency `json:"dependencies"`
}

type cdxMetadata struct {
	Tools     cdxTools     `json:"tools"`
	Component cdxComponent `json:"component"`
}

type cdxTools struct {
	Components []cdxComponent `json:"components"`
}

type cdxHash struct {
	Alg     string `json:"alg"`
	Content string `json:"content"`
}

type cdxProperty struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type cdxComponent struct {
	BOMRef     string        `json:"bom-ref,omitempty"`
	Type       string        `json:"type"`
	Name       string        `json:"name"`
	Version    string        `json:"version,omitempty"`
	PURL       string        `json:"purl,omitempty"`
	Hashes     []cdxHash     `json:"hashes,omitempty"`
	Properties []cdxProperty `json:"properties,omitempty"`
}

type cdxDependency struct {
	Ref       string   `json:"ref"`
	DependsOn []string `json:"dependsOn,omitempty"`
}

func main() {
	binPath := flag.String("binary", "", "path to compiled Go binary to inspect via debug/buildinfo")
	version := flag.String("version", "", "release version string (e.g. 2.5.0)")
	targetOS := flag.String("goos", "", "optional target GOOS override (auto-detected from buildinfo)")
	targetArch := flag.String("goarch", "", "optional target GOARCH override (auto-detected from buildinfo)")
	commit := flag.String("commit", "", "optional source VCS commit SHA override")
	outPath := flag.String("out", "", "output CycloneDX 1.5 JSON file path (default: stdout)")
	flag.Parse()

	if strings.TrimSpace(*binPath) == "" {
		fmt.Fprintln(os.Stderr, "gen-sbom: -binary is required")
		os.Exit(2)
	}
	raw, err := generateSBOMWithMeta(*binPath, strings.TrimSpace(*version), strings.TrimSpace(*targetOS), strings.TrimSpace(*targetArch), strings.TrimSpace(*commit))
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-sbom: %v\n", err)
		os.Exit(1)
	}
	if strings.TrimSpace(*outPath) == "" {
		_, _ = os.Stdout.Write(raw)
		return
	}
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "gen-sbom: create output dir: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gen-sbom: write %s: %v\n", *outPath, err)
		os.Exit(1)
	}
}

func generateSBOM(binaryPath, releaseVersion string) ([]byte, error) {
	return generateSBOMWithMeta(binaryPath, releaseVersion, "", "", "")
}

func generateSBOMWithMeta(binaryPath, releaseVersion, goosOverride, goarchOverride, commitOverride string) ([]byte, error) {
	bi, err := buildinfo.ReadFile(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("read buildinfo from %q: %w", binaryPath, err)
	}
	binSHA, err := fileSHA256Hex(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("hash binary %q: %w", binaryPath, err)
	}
	mainPath := strings.TrimSpace(bi.Main.Path)
	if mainPath == "" {
		mainPath = "github.com/ilkerkarakaya/keepneuro"
	}
	ver := strings.TrimPrefix(strings.TrimSpace(releaseVersion), "v")
	if ver == "" {
		ver = strings.TrimPrefix(strings.TrimSpace(bi.Main.Version), "v")
	}
	if ver == "" || ver == "(devel)" {
		return nil, errors.New("could not determine release version (pass -version X.Y.Z)")
	}

	var biOS, biArch, biRev string
	for _, s := range bi.Settings {
		switch s.Key {
		case "GOOS":
			biOS = strings.TrimSpace(s.Value)
		case "GOARCH":
			biArch = strings.TrimSpace(s.Value)
		case "vcs.revision":
			biRev = strings.TrimSpace(s.Value)
		}
	}
	targetOS := strings.TrimSpace(goosOverride)
	if biOS != "" {
		if targetOS != "" && targetOS != biOS {
			return nil, fmt.Errorf("target OS override %q conflicts with binary buildinfo GOOS %q", targetOS, biOS)
		}
		targetOS = biOS
	}
	targetArch := strings.TrimSpace(goarchOverride)
	if biArch != "" {
		if targetArch != "" && targetArch != biArch {
			return nil, fmt.Errorf("target arch override %q conflicts with binary buildinfo GOARCH %q", targetArch, biArch)
		}
		targetArch = biArch
	}
	vcsRev := strings.TrimSpace(commitOverride)
	if vcsRev == "" {
		vcsRev = biRev
	}

	var props []cdxProperty
	if targetOS != "" {
		props = append(props, cdxProperty{Name: "keepneuro:target_os", Value: targetOS})
	}
	if targetArch != "" {
		props = append(props, cdxProperty{Name: "keepneuro:target_arch", Value: targetArch})
	}
	if vcsRev != "" {
		props = append(props, cdxProperty{Name: "keepneuro:vcs_revision", Value: vcsRev})
	}
	props = append(props, cdxProperty{Name: "keepneuro:dependency_graph", Value: "flat-buildinfo-inventory"})

	rootPURL := golangPURL(mainPath, "v"+ver)
	rootComp := cdxComponent{
		BOMRef:     rootPURL,
		Type:       "application",
		Name:       "keepneuro",
		Version:    ver,
		PURL:       rootPURL,
		Hashes:     []cdxHash{{Alg: "SHA-256", Content: binSHA}},
		Properties: props,
	}

	seen := make(map[string]cdxComponent, len(bi.Deps))
	for _, dep := range bi.Deps {
		if dep == nil {
			continue
		}
		eff := dep
		if dep.Replace != nil {
			eff = dep.Replace
		}
		modPath := strings.TrimSpace(eff.Path)
		modVer := strings.TrimSpace(eff.Version)
		if modPath == "" || modVer == "" {
			return nil, fmt.Errorf("unresolved dependency in buildinfo: path=%q version=%q", eff.Path, eff.Version)
		}
		purl := golangPURL(modPath, modVer)
		seen[purl] = cdxComponent{
			BOMRef:  purl,
			Type:    "library",
			Name:    modPath,
			Version: modVer,
			PURL:    purl,
		}
	}

	components := make([]cdxComponent, 0, len(seen))
	for _, c := range seen {
		components = append(components, c)
	}
	sort.Slice(components, func(i, j int) bool {
		if components[i].Name != components[j].Name {
			return components[i].Name < components[j].Name
		}
		return components[i].Version < components[j].Version
	})

	depRefs := make([]string, 0, len(components))
	deps := make([]cdxDependency, 0, len(components)+1)
	for _, c := range components {
		depRefs = append(depRefs, c.BOMRef)
	}
	deps = append(deps, cdxDependency{Ref: rootComp.BOMRef, DependsOn: depRefs})
	for _, c := range components {
		deps = append(deps, cdxDependency{Ref: c.BOMRef})
	}

	goVer := strings.TrimSpace(bi.GoVersion)
	if goVer == "" {
		goVer = "unknown"
	}
	bom := cdxBOM{
		BOMFormat:   "CycloneDX",
		SpecVersion: "1.5",
		Version:     1,
		Metadata: cdxMetadata{
			Tools: cdxTools{
				Components: []cdxComponent{
					{Type: "application", Name: "go-toolchain", Version: goVer},
					{Type: "application", Name: "keepneuro-gen-sbom", Version: ver},
				},
			},
			Component: rootComp,
		},
		Components:   components,
		Dependencies: deps,
	}

	b, err := json.MarshalIndent(bom, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal CycloneDX JSON: %w", err)
	}
	return append(b, '\n'), nil
}

func fileSHA256Hex(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func golangPURL(modPath, version string) string {
	parts := strings.Split(strings.Trim(modPath, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "pkg:golang/" + strings.Join(parts, "/") + "@" + url.QueryEscape(version)
}
