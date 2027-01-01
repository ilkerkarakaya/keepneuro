package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/projectmap"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

const (
	obsidianIndexMarker = "<!-- keepneuro-generated-obsidian-index -->"
	maxObsidianNoteRead = 512 << 10
	maxObsidianMapRead  = 4 << 20
	maxObsidianNotes    = 2000
	maxObsidianClusters = 200
)

// ObsidianOpts controls `kn obsidian` vault configuration and hub generation.
type ObsidianOpts struct {
	Force  bool
	DryRun bool
	// Map also writes a card for each connected document, shared name and code
	// folder. It reads the whole index, so only explicit commands ask for it.
	Map   bool
	Graph *projectmap.Graph // a map that was just built, or nil
}

// ObsidianReport summarizes the local Obsidian vault setup inside <root>/.brain/.
type ObsidianReport struct {
	ProjectRoot    string   `json:"project_root"`
	BrainDir       string   `json:"brain_dir"`
	VaultPath      string   `json:"vault_path"`
	IndexPath      string   `json:"index_path"`
	Written        []string `json:"written,omitempty"`
	Preserved      []string `json:"preserved,omitempty"`
	WikiPages      int      `json:"wiki_pages"`
	DecisionCount  int      `json:"decisions"`
	SolvedCount    int      `json:"solved"`
	HasRules       bool     `json:"has_rules"`
	SharedClusters int      `json:"shared_clusters"`
	DocumentCards  int      `json:"document_cards"`
	NameCards      int      `json:"name_cards"`
	CodeCards      int      `json:"code_cards"`
	CardsWritten   int      `json:"cards_written"`
	CardsRemoved   int      `json:"cards_removed"`
	CardDir        string   `json:"card_folder,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

type obsidianNote struct {
	VaultLink string   // vault-relative link without .md (e.g. "wiki/arch" or "memory/decisions/tls")
	Title     string   // sanitized display title
	Kind      string   // "wiki", "decision", "solved", "rules"
	Evidence  []string // non-ignored sanitized source paths declared in frontmatter
}

type obsidianWritePlan struct {
	rel     string
	body    []byte
	existed bool
	preHash string
}

const obsidianGraphJSON = `{
  "search": "-file:_kn_map",
  "showTags": false,
  "showAttachments": false,
  "hideUnresolved": true,
  "showOrphans": true,
  "colorGroups": [
    {
      "query": "path:_kn_map/parts",
      "color": { "a": 1, "rgb": 16755507 }
    },
    {
      "query": "path:_kn_map/documents",
      "color": { "a": 1, "rgb": 10395294 }
    },
    {
      "query": "path:_kn_map/code",
      "color": { "a": 1, "rgb": 10181046 }
    },
    {
      "query": "path:wiki",
      "color": { "a": 1, "rgb": 5886314 }
    },
    {
      "query": "path:memory/decisions",
      "color": { "a": 1, "rgb": 16765503 }
    },
    {
      "query": "path:memory/solved",
      "color": { "a": 1, "rgb": 4118196 }
    },
    {
      "query": "path:memory/rules",
      "color": { "a": 1, "rgb": 16739246 }
    }
  ],
  "showArrow": true,
  "textFadeMultiplier": 0,
  "nodeSizeMultiplier": 1.4,
  "lineSizeMultiplier": 1,
  "repelStrength": 12,
  "linkStrength": 1,
  "linkDistance": 140,
  "scale": 1,
  "centerStrength": 0.45,
  "collapse-filter": false,
  "collapse-color-groups": false,
  "collapse-display": false,
  "collapse-forces": false,
  "close": false
}
`

// oldGraphSHA is the graph.json that kn 2.7 and older wrote. An unchanged copy
// is updated, and a file that Obsidian or a person changed is kept.
const oldGraphSHA = "9b6128609da7326bc392f8830ac2c1fc6f0ff3c4a77e2b6a549c4702c91b04b5"

const obsidianCorePluginsJSON = `{
  "file-explorer": true,
  "global-search": true,
  "switcher": true,
  "graph": true,
  "backlink": true,
  "outgoing-link": true,
  "tag-pane": true,
  "properties": true,
  "page-preview": true,
  "outline": true,
  "command-palette": true,
  "bookmarks": true,
  "editor-status": true,
  "file-recovery": true
}
`

const obsidianAppearanceJSON = `{
  "enabledCssSnippets": [
    "keepneuro"
  ]
}
`

const obsidianSnippetCSS = `/* KeepNeuro Obsidian Vault styling — managed safely by 'kn obsidian' */
.graph-view.color-fill-highlight {
  color: #ffd23f;
}
.callout[data-callout="evidence"] {
  --callout-color: 89, 209, 106;
}
.callout[data-callout="decision"] {
  --callout-color: 255, 210, 63;
}
`

// SetupObsidian configures <brainDir>/.obsidian/ (graph color groups, enabled Graph View plugin,
// CSS snippet) and generates a deterministic, zero-LLM <brainDir>/_kn_map.md Map of Content
// linking eligible non-ignored wiki and memory notes via Obsidian [[wikilinks]].
// Existing user-owned Obsidian configs and non-KeepNeuro _kn_map.md files are preserved unless opts.Force is true.
// Both <brainDir>/.obsidian/ and <brainDir>/_kn_map.md are excluded from KeepNeuro's retrieval index so
// Obsidian setup adds zero token overhead to hooks or recall without hiding any user-authored index.md.
func SetupObsidian(root string, opts ObsidianOpts) (ObsidianReport, error) {
	canonRoot, err := workspace.ResolveRoot(root)
	if err != nil {
		return ObsidianReport{}, err
	}
	brainDir, err := schema.ResolveBrainDir(canonRoot)
	if err != nil {
		return ObsidianReport{}, err
	}
	brainAbs, err := resolveNoSymlink(canonRoot, brainDir)
	if err != nil {
		return ObsidianReport{}, err
	}
	bfi, err := os.Lstat(brainAbs)
	if errors.Is(err, os.ErrNotExist) {
		return ObsidianReport{}, fmt.Errorf("%s not found in %s; run 'kn init' first", brainDir, canonRoot)
	}
	if err != nil {
		return ObsidianReport{}, err
	}
	if bfi.Mode()&os.ModeSymlink != 0 || !bfi.IsDir() {
		return ObsidianReport{}, fmt.Errorf("%s must be a real directory inside %s", brainDir, canonRoot)
	}

	rootHandle, err := os.OpenRoot(canonRoot)
	if err != nil {
		return ObsidianReport{}, fmt.Errorf("open project root: %w", err)
	}
	defer func() { _ = rootHandle.Close() }()

	matcher, merr := workspace.NewIgnoreMatcher(canonRoot)
	if merr != nil {
		return ObsidianReport{}, fmt.Errorf("load ignore rules: %w", merr)
	}

	notes, scanWarnings, err := scanObsidianVaultNotes(rootHandle, canonRoot, brainDir, matcher)
	if err != nil {
		return ObsidianReport{}, err
	}

	mapRel := schema.BrainObsidianMapRel(brainDir)
	rep := ObsidianReport{
		ProjectRoot: canonRoot,
		BrainDir:    brainDir,
		VaultPath:   brainAbs,
		IndexPath:   mapRel,
		Warnings:    scanWarnings,
	}

	var wikis, decisions, solved []obsidianNote
	var rulesNote *obsidianNote
	for i := range notes {
		n := notes[i]
		switch n.Kind {
		case "wiki":
			wikis = append(wikis, n)
		case "decision":
			decisions = append(decisions, n)
		case "solved":
			solved = append(solved, n)
		case "rules":
			cp := n
			rulesNote = &cp
		}
	}
	rep.WikiPages = len(wikis)
	rep.DecisionCount = len(decisions)
	rep.SolvedCount = len(solved)
	rep.HasRules = rulesNote != nil

	indexContent, clusters := renderObsidianIndex(brainDir, wikis, decisions, solved, rulesNote, matcher)
	rep.SharedClusters = clusters

	// Phase 1: Validate ALL destinations (symlinks, file types, pre-hashes) BEFORE writing
	// any file so a bad destination never leaves partial mutations behind.
	obsBase := schema.BrainObsidianRel(brainDir)
	staticTargets := [][2]string{
		{obsBase + "/graph.json", obsidianGraphJSON},
		{obsBase + "/core-plugins.json", obsidianCorePluginsJSON},
		{obsBase + "/appearance.json", obsidianAppearanceJSON},
		{obsBase + "/snippets/keepneuro.css", obsidianSnippetCSS},
	}

	var plans []obsidianWritePlan
	for _, t := range staticTargets {
		rel, body := t[0], []byte(t[1])
		if _, err := resolveNoSymlink(canonRoot, rel); err != nil {
			return ObsidianReport{}, fmt.Errorf("obsidian target %s: %w", rel, err)
		}
		existed, raw, preHash, rerr := readRootRegularFileWithBytes(rootHandle, rel, maxObsidianNoteRead)
		if rerr != nil {
			return ObsidianReport{}, fmt.Errorf("inspect %s: %w", rel, rerr)
		}
		if existed && !opts.Force && preHash != oldGraphSHA {
			rep.Preserved = append(rep.Preserved, rel)
			if opts.Map && strings.HasSuffix(rel, "/graph.json") && !bytes.Contains(raw, []byte("_kn_map/parts")) {
				rep.Warnings = append(rep.Warnings, "your graph settings were kept, so the new cards have no colors. kn obsidian --force resets the settings and adds them")
			}
			continue
		}
		plans = append(plans, obsidianWritePlan{rel: rel, body: body, existed: existed, preHash: preHash})
	}

	if _, err := resolveNoSymlink(canonRoot, mapRel); err != nil {
		return ObsidianReport{}, fmt.Errorf("obsidian map %s: %w", mapRel, err)
	}
	mapExisted, mapBytes, mapHash, mapErr := readRootRegularFileWithBytes(rootHandle, mapRel, maxObsidianMapRead)
	if mapErr != nil {
		return ObsidianReport{}, fmt.Errorf("inspect %s: %w", mapRel, mapErr)
	}
	if hub := sealMapFile(indexContent); mapExisted && !opts.Force && !isUntouchedMapFile(mapBytes) && !isUntouchedOldHub(mapBytes, indexContent) {
		rep.Preserved = append(rep.Preserved, mapRel)
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("kept %s because it has text or links that kn did not write or can no longer explain. Move what you need to another note, then run kn obsidian --force", mapRel))
	} else if !bytes.Equal(mapBytes, hub) {
		plans = append(plans, obsidianWritePlan{rel: mapRel, body: hub, existed: mapExisted, preHash: mapHash})
	}

	// Phase 2: Publish validated targets via handle-bound root atomic writes.
	for _, p := range plans {
		if !opts.DryRun {
			if err := workspace.WriteFileAtomicInRoot(rootHandle, canonRoot, p.rel, p.body, 0o644, !p.existed, p.preHash); err != nil {
				return ObsidianReport{}, fmt.Errorf("write %s: %w", p.rel, err)
			}
		}
		rep.Written = append(rep.Written, p.rel)
	}

	if opts.Map {
		cards, err := writeMapCards(context.Background(), canonRoot, brainDir, opts)
		if err != nil {
			return rep, fmt.Errorf("map cards: %w", err)
		}
		rep.DocumentCards, rep.NameCards, rep.CodeCards = cards.Documents, cards.Parts, cards.Code
		rep.CardsWritten, rep.CardsRemoved, rep.CardDir = cards.Written, cards.Removed, schema.BrainMapDirRel(brainDir)
		rep.Preserved = append(rep.Preserved, cards.Preserved...)
		rep.Warnings = append(rep.Warnings, cards.Limits...)
	}
	if rep.WikiPages == 0 && rep.DecisionCount == 0 && rep.SolvedCount == 0 && !rep.HasRules {
		rep.Warnings = append(rep.Warnings, "no wiki or memory notes found yet; run '/kn ingest --deep' or 'kn remember' then re-run 'kn obsidian' to populate graph links")
	}
	return rep, nil
}

// RefreshObsidianQuiet best-effort initializes/refreshes .brain/.obsidian/ and .brain/_kn_map.md
// after Init, ingest --apply, remember, supersede, or sync so Obsidian Graph View stays live
// automatically with zero extra commands and zero errors on custom/read-only setups.
func RefreshObsidianQuiet(root string) {
	_, _ = SetupObsidian(root, ObsidianOpts{})
}

// RefreshMapQuiet also updates the cards, but only where someone created them
// with kn obsidian before.
func RefreshMapQuiet(root string) {
	opts := ObsidianOpts{}
	if canonRoot, err := workspace.ResolveRoot(root); err == nil {
		if brainDir, err := schema.ResolveBrainDir(canonRoot); err == nil {
			fi, err := os.Lstat(filepath.Join(canonRoot, filepath.FromSlash(schema.BrainMapDirRel(brainDir))))
			opts.Map = err == nil && fi.IsDir()
		}
	}
	_, _ = SetupObsidian(root, opts)
}

// IgnorePathsOpts controls `kn ignore` entries added to <brainDir>/.brain-ignore.
type IgnorePathsOpts struct {
	Paths    []string
	Archives bool
}

// IgnorePathsReport summarizes entries added to <brainDir>/.brain-ignore.
type IgnorePathsReport struct {
	ProjectRoot string   `json:"project_root"`
	IgnoreFile  string   `json:"ignore_file"`
	Added       []string `json:"added,omitempty"`
	AlreadySet  []string `json:"already_set,omitempty"`
	Indexed     int      `json:"indexed"`
}

// AddBrainIgnorePaths appends deduplicated, escaped entries (and/or detected archive dirs)
// to <brainDir>/.brain-ignore via os.OpenRoot atomic write without clobbering existing rules.
func AddBrainIgnorePaths(root string, opts IgnorePathsOpts) (IgnorePathsReport, error) {
	canonRoot, err := workspace.ResolveRoot(root)
	if err != nil {
		return IgnorePathsReport{}, err
	}
	brainDir, err := schema.ResolveBrainDir(canonRoot)
	if err != nil {
		return IgnorePathsReport{}, err
	}
	ignRel := schema.BrainIgnoreRel(brainDir)
	if _, err := resolveNoSymlink(canonRoot, ignRel); err != nil {
		return IgnorePathsReport{}, fmt.Errorf("ignore file %s: %w", ignRel, err)
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return IgnorePathsReport{}, fmt.Errorf("open project root: %w", err)
	}
	defer func() { _ = rh.Close() }()

	existed, existingBytes, preHash, rerr := readRootRegularFileWithBytes(rh, ignRel, maxObsidianNoteRead)
	if rerr != nil {
		return IgnorePathsReport{}, fmt.Errorf("read %s: %w", ignRel, rerr)
	}
	if !existed {
		return IgnorePathsReport{}, fmt.Errorf("%s not found; run 'kn init' first", ignRel)
	}

	var candidates []string
	if opts.Archives {
		for _, c := range detectArchiveCandidateDirs(canonRoot) {
			candidates = append(candidates, escapeBrainIgnoreRule(c))
		}
	}
	for _, raw := range opts.Paths {
		p := strings.TrimSpace(filepath.ToSlash(raw))
		if p == "" || strings.ContainsAny(p, "\r\n#") || strings.Contains(p, "..") {
			continue
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(p, "./"), "/")
		trimmed = strings.TrimPrefix(trimmed, "/")
		if trimmed == "" {
			continue
		}
		// If it exists as a directory at project root, anchor it as /<escaped>/; otherwise keep pattern clean.
		if fi, serr := rh.Lstat(trimmed); serr == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			candidates = append(candidates, escapeBrainIgnoreRule(trimmed))
		} else if strings.HasSuffix(p, "/") {
			candidates = append(candidates, escapeBrainIgnoreRule(trimmed))
		} else {
			candidates = append(candidates, trimmed)
		}
	}

	rep := IgnorePathsReport{ProjectRoot: canonRoot, IgnoreFile: ignRel}
	if len(candidates) == 0 {
		return rep, nil
	}

	existingText := strings.ReplaceAll(string(existingBytes), "\r\n", "\n")
	activeLines := map[string]bool{}
	for _, line := range strings.Split(existingText, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		activeLines[t] = true
	}

	seenNew := map[string]bool{}
	var toAdd []string
	for _, rule := range candidates {
		if seenNew[rule] {
			continue
		}
		seenNew[rule] = true
		if activeLines[rule] {
			rep.AlreadySet = append(rep.AlreadySet, rule)
			continue
		}
		toAdd = append(toAdd, rule)
		rep.Added = append(rep.Added, rule)
	}
	if len(toAdd) == 0 {
		return rep, nil
	}

	var b strings.Builder
	b.WriteString(existingText)
	if len(existingText) > 0 && !strings.HasSuffix(existingText, "\n") {
		b.WriteByte('\n')
	}
	for _, rule := range toAdd {
		b.WriteString(rule)
		b.WriteByte('\n')
	}
	if err := workspace.WriteFileAtomicInRoot(rh, canonRoot, ignRel, []byte(b.String()), 0o644, false, preHash); err != nil {
		return IgnorePathsReport{}, fmt.Errorf("update %s: %w", ignRel, err)
	}
	return rep, nil
}

func readRootRegularFileWithBytes(rh *os.Root, rel string, maxBytes int64) (bool, []byte, string, error) {
	fi, err := rh.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, "", nil
	}
	if err != nil {
		return false, nil, "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, nil, "", fmt.Errorf("%w: %s", workspace.ErrSymlinkPath, rel)
	}
	if !fi.Mode().IsRegular() {
		return false, nil, "", fmt.Errorf("%s is not a regular file", rel)
	}
	if fi.Size() > maxBytes {
		return false, nil, "", fmt.Errorf("%w: %s", workspace.ErrFileTooLarge, rel)
	}
	f, err := rh.Open(rel)
	if err != nil {
		return false, nil, "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return false, nil, "", err
	}
	if int64(len(data)) > maxBytes {
		return false, nil, "", fmt.Errorf("%w: %s", workspace.ErrFileTooLarge, rel)
	}
	sum := sha256.Sum256(data)
	return true, data, hex.EncodeToString(sum[:]), nil
}

func scanObsidianVaultNotes(rh *os.Root, canonRoot, brainDir string, matcher *workspace.IgnoreMatcher) ([]obsidianNote, []string, error) {
	var notes []obsidianNote
	var warnings []string

	scanSubdir := func(subRel, kind string) error {
		fullRel := brainDir + "/" + subRel
		fi, err := rh.Lstat(fullRel)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			warnings = append(warnings, fmt.Sprintf("skipped non-directory or symlinked %s", fullRel))
			return nil
		}
		subRoot, err := rh.OpenRoot(fullRel)
		if err != nil {
			return err
		}
		defer func() { _ = subRoot.Close() }()

		return fs.WalkDir(subRoot.FS(), ".", func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if p == "." {
				return nil
			}
			norm := path.Clean(filepath.ToSlash(p))
			relFromRoot := fullRel + "/" + norm
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") || matcher.Match(relFromRoot, true) {
					return fs.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				return nil
			}
			if len(notes) >= maxObsidianNotes {
				return nil
			}
			// Atomic identity-bound, symlink-safe, active-ignore-verified read.
			_, raw, rerr := workspace.ReadNonIgnoredRegularFile(rh, canonRoot, relFromRoot, maxObsidianNoteRead, matcher)
			if rerr != nil {
				return nil
			}
			vaultRel := strings.TrimSuffix(subRel+"/"+norm, ".md")
			title, ev := parseObsidianNoteMeta(raw, strings.TrimSuffix(d.Name(), filepath.Ext(d.Name())), matcher)
			notes = append(notes, obsidianNote{
				VaultLink: vaultRel,
				Title:     title,
				Kind:      kind,
				Evidence:  ev,
			})
			return nil
		})
	}

	for _, spec := range [][2]string{
		{"wiki", "wiki"},
		{"memory/decisions", "decision"},
		{"memory/solved", "solved"},
	} {
		if err := scanSubdir(spec[0], spec[1]); err != nil {
			return nil, warnings, err
		}
	}

	rulesRel := schema.BrainRulesRel(brainDir)
	if _, raw, rerr := workspace.ReadNonIgnoredRegularFile(rh, canonRoot, rulesRel, maxObsidianNoteRead, matcher); rerr == nil && len(bytes.TrimSpace(raw)) > 0 {
		_, ev := parseObsidianNoteMeta(raw, "rules", matcher)
		notes = append(notes, obsidianNote{
			VaultLink: "memory/rules",
			Title:     "Project Rules",
			Kind:      "rules",
			Evidence:  ev,
		})
	}

	sort.Slice(notes, func(i, j int) bool { return notes[i].VaultLink < notes[j].VaultLink })
	return notes, warnings, nil
}

func parseObsidianNoteMeta(raw []byte, fallbackSlug string, matcher *workspace.IgnoreMatcher) (string, []string) {
	title := strings.ReplaceAll(strings.ReplaceAll(fallbackSlug, "-", " "), "_", " ")
	var evSet []string
	seenEv := map[string]struct{}{}
	addEv := func(p string) {
		p = strings.TrimPrefix(path.Clean(filepath.ToSlash(strings.TrimSpace(p))), "./")
		if p == "" || p == "." || strings.HasPrefix(p, "..") || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\r\n[]|") {
			return
		}
		if matcher != nil && matcher.Match(p, false) {
			return
		}
		if _, ok := seenEv[p]; ok {
			return
		}
		seenEv[p] = struct{}{}
		evSet = append(evSet, p)
	}

	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	body := text
	if strings.HasPrefix(text, "---\n") {
		if end := strings.Index(text[4:], "\n---\n"); end >= 0 {
			fmText := text[4 : 4+end]
			body = text[4+end+5:]
			var fm map[string]any
			if yaml.Unmarshal([]byte(fmText), &fm) == nil && fm != nil {
				if t, ok := fm["title"].(string); ok && strings.TrimSpace(t) != "" {
					title = strings.TrimSpace(t)
				}
				if evList, ok := fm["evidence"].([]any); ok {
					for _, item := range evList {
						switch v := item.(type) {
						case string:
							addEv(v)
						case map[string]any:
							if p, ok := v["path"].(string); ok {
								addEv(p)
							}
						}
					}
				}
				if hashes, ok := fm["evidence_hashes"].(map[string]any); ok {
					for k := range hashes {
						addEv(k)
					}
				}
			}
		}
	}

	if title == "" || title == strings.ReplaceAll(strings.ReplaceAll(fallbackSlug, "-", " "), "_", " ") {
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "# ") {
				h := strings.TrimSpace(strings.TrimPrefix(line, "# "))
				if h != "" {
					title = h
					break
				}
			}
		}
	}

	title = sanitizeObsidianLabel(title)
	if title == "" {
		title = sanitizeObsidianLabel(fallbackSlug)
	}
	sort.Strings(evSet)
	return title, evSet
}

func sanitizeObsidianLabel(s string) string {
	s, _, _ = security.SanitizeText(strings.TrimSpace(s))
	s = strings.NewReplacer("\r", " ", "\n", " ", "|", "-", "[", "(", "]", ")").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	if runes := []rune(s); len(runes) > 120 {
		s = strings.TrimSpace(string(runes[:120]))
	}
	return s
}

func renderObsidianIndex(brainDir string, wikis, decisions, solved []obsidianNote, rules *obsidianNote, matcher *workspace.IgnoreMatcher) (string, int) {
	var b strings.Builder
	b.WriteString(obsidianIndexMarker + "\n")
	b.WriteString("# Project Brain Map\n\n")
	b.WriteString("Open this `" + brainDir + "/` folder as an Obsidian vault and press **Ctrl+G** / **Cmd+G** to explore the live knowledge graph.\n")
	b.WriteString("Refresh this map anytime with `kn obsidian` (zero LLM calls; excluded from KeepNeuro hook retrieval).\n\n")

	writeSection := func(heading string, items []obsidianNote) {
		if len(items) == 0 {
			return
		}
		b.WriteString("## " + heading + "\n\n")
		for _, it := range items {
			fmt.Fprintf(&b, "- [[%s|%s]]\n", it.VaultLink, it.Title)
		}
		b.WriteByte('\n')
	}

	writeSection("Wiki Pages", wikis)
	writeSection("Decisions", decisions)
	writeSection("Solved Fixes", solved)
	if rules != nil {
		b.WriteString("## Project Rules\n\n")
		fmt.Fprintf(&b, "- [[%s|%s]]\n\n", rules.VaultLink, rules.Title)
	}

	// Build deterministic shared-source clusters strictly from non-ignored evidence citations.
	bySource := map[string][]obsidianNote{}
	allNotes := make([]obsidianNote, 0, len(wikis)+len(decisions)+len(solved)+1)
	allNotes = append(allNotes, wikis...)
	allNotes = append(allNotes, decisions...)
	allNotes = append(allNotes, solved...)
	if rules != nil {
		allNotes = append(allNotes, *rules)
	}
	for _, n := range allNotes {
		seenKey := map[string]struct{}{}
		for _, ev := range n.Evidence {
			if matcher != nil && matcher.Match(ev, false) {
				continue
			}
			key := ev
			if idx := strings.IndexByte(ev, '/'); idx > 0 {
				topDir := ev[:idx]
				if matcher != nil && matcher.Match(topDir, true) {
					continue
				}
				key = topDir + "/"
			}
			if _, ok := seenKey[key]; ok {
				continue
			}
			seenKey[key] = struct{}{}
			bySource[key] = append(bySource[key], n)
		}
	}
	var clusterKeys []string
	for k, list := range bySource {
		if len(list) >= 2 {
			clusterKeys = append(clusterKeys, k)
		}
	}
	sort.Strings(clusterKeys)
	if len(clusterKeys) > maxObsidianClusters {
		clusterKeys = clusterKeys[:maxObsidianClusters]
	}
	if len(clusterKeys) > 0 {
		b.WriteString("## Shared-Source Clusters\n\n")
		for _, k := range clusterKeys {
			list := bySource[k]
			links := make([]string, 0, len(list))
			for _, it := range list {
				links = append(links, fmt.Sprintf("[[%s|%s]]", it.VaultLink, it.Title))
			}
			fmt.Fprintf(&b, "- `%s`: %s\n", sanitizeObsidianLabel(k), strings.Join(links, " · "))
		}
		b.WriteByte('\n')
	}

	return b.String(), len(clusterKeys)
}
