package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/lazy"
	"github.com/ilkerkarakaya/keepneuro/internal/projectmap"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

// Every generated map file ends with a checksum of its own content. A file is
// replaced or removed only while that checksum still fits, so text that
// someone added to a generated file is never lost.

const mapSealPrefix = "<!-- keepneuro-generated sha256:"

func sealMapFile(body string) []byte {
	body = strings.TrimRight(body, "\n") + "\n\n"
	sum := sha256.Sum256([]byte(body))
	return []byte(body + mapSealPrefix + hex.EncodeToString(sum[:]) + " -->\n")
}

// isUntouchedMapFile reports whether raw is exactly what kn wrote.
func isUntouchedMapFile(raw []byte) bool {
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	i := bytes.LastIndex(raw, []byte(mapSealPrefix))
	return i >= 0 && bytes.Equal(sealMapFile(string(raw[:i])), raw)
}

// The hub of kn 2.7 and older had no checksum. Its lines had only a few shapes.
// The two sentences are compared completely, because someone can add a remark
// to them too.
var oldHubLineRe = lazy.Regexp(`^(?:|<!-- keepneuro-generated-obsidian-index -->|# Project Brain Map|## (?:Wiki Pages|Decisions|Solved Fixes|Project Rules|Shared-Source Clusters)|- \[\[[^\]]+\]\]|- ` + "`[^`]+`" + `: \[\[[^\]]+\]\](?: · \[\[[^\]]+\]\])*|` +
	"Open this `\\.?brain/` folder as an Obsidian vault and press \\*\\*Ctrl\\+G\\*\\* / \\*\\*Cmd\\+G\\*\\* to explore the live knowledge graph\\.|" +
	"Refresh this map anytime with `kn obsidian` \\(zero LLM calls; excluded from KeepNeuro hook retrieval\\)\\.)$")

var hubLinkRe = lazy.Regexp(`\[\[[^\]]+\]\]`)

// A link that someone added looks like a generated one. So an old hub counts as
// untouched only when the new hub has every one of its entries: then replacing
// it loses nothing.
func isUntouchedOldHub(raw []byte, hub string) bool {
	if !bytes.HasPrefix(raw, []byte(obsidianIndexMarker)) || bytes.Contains(raw, []byte(mapSealPrefix)) {
		return false
	}
	for _, l := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if !oldHubLineRe().MatchString(l) || strings.HasPrefix(l, "- [[") && !strings.Contains("\n"+hub, "\n"+l+"\n") {
			return false
		}
		if folder, _, ok := strings.Cut(l, "`: "); ok && strings.HasPrefix(l, "- `") && !strings.Contains("\n"+hub, "\n"+folder+"`: ") {
			return false
		}
		// The list of a cluster grows with new pages, but each link must remain.
		for _, link := range hubLinkRe().FindAllString(l, -1) {
			if !strings.Contains(hub, link) {
				return false
			}
		}
	}
	return true
}

type mapCardsReport struct {
	Written, Unchanged, Removed int
	Preserved, Limits           []string
	Documents, Parts, Code      int
}

// writeMapCards brings the card folder up to date. It writes only what changed.
func writeMapCards(ctx context.Context, canonRoot, brainDir string, opts ObsidianOpts) (mapCardsReport, error) {
	var rep mapCardsReport
	g := opts.Graph
	if g == nil {
		cfg, err := schema.LoadConfig(canonRoot)
		if err != nil {
			return rep, err
		}
		ps, err := workspace.ResolveProjectState(canonRoot, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{})
		if err != nil {
			return rep, err
		}
		store, err := index.OpenReadOnly(ps.StateDir, canonRoot)
		if err != nil {
			return rep, err
		}
		defer store.Close()
		if g, err = projectmap.Build(ctx, store); err != nil {
			return rep, err
		}
	}
	mapDir := schema.BrainMapDirRel(brainDir)
	cards, limits := g.Cards(path.Base(mapDir), brainDir)
	rep.Limits = limits
	want := map[string][]byte{}
	for _, c := range cards {
		switch dir, _, _ := strings.Cut(c.Rel, "/"); dir {
		case "documents":
			rep.Documents++
		case "parts":
			rep.Parts++
		case "code":
			rep.Code++
		}
		want[mapDir+"/"+c.Rel] = sealMapFile(c.Body)
	}
	if _, err := resolveNoSymlink(canonRoot, mapDir); err != nil {
		return rep, fmt.Errorf("map folder %s: %w", mapDir, err)
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return rep, err
	}
	defer rh.Close()
	have, err := listMapFiles(rh, mapDir)
	if err != nil {
		return rep, err
	}
	if len(want) > 0 && have[mapDir+"/.gitignore"] == "" && !opts.DryRun {
		// The cards can be built again anywhere, so they stay out of Git.
		if err := workspace.WriteFileAtomicInRoot(rh, canonRoot, mapDir+"/.gitignore", []byte("*\n"), 0o644, true, ""); err != nil && !errors.Is(err, os.ErrExist) {
			return rep, err
		}
	}
	for _, rel := range sortedKeys(want) {
		existing, raw, hash, err := readRootRegularFileWithBytes(rh, rel, maxObsidianNoteRead)
		if err != nil {
			return rep, fmt.Errorf("inspect %s: %w", rel, err)
		}
		if existing && bytes.Equal(raw, want[rel]) {
			rep.Unchanged++
			continue
		}
		if existing && !opts.Force && !isUntouchedMapFile(raw) {
			rep.Preserved = append(rep.Preserved, rel)
			continue
		}
		rep.Written++
		if opts.DryRun {
			continue
		}
		if err := workspace.WriteFileAtomicInRoot(rh, canonRoot, rel, want[rel], 0o644, !existing, hash); err != nil {
			return rep, fmt.Errorf("write %s: %w", rel, err)
		}
	}
	for _, rel := range sortedKeys(have) {
		if want[rel] != nil || path.Ext(rel) != ".md" {
			continue
		}
		if removed, err := removeUntouchedMapFile(rh, canonRoot, rel, opts.DryRun); err != nil {
			return rep, err
		} else if removed {
			rep.Removed++
		} else {
			rep.Preserved = append(rep.Preserved, rel)
		}
	}
	return rep, nil
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func removeUntouchedMapFile(rh *os.Root, canonRoot, rel string, dryRun bool) (bool, error) {
	exists, raw, hash, err := readRootRegularFileWithBytes(rh, rel, maxObsidianNoteRead)
	if err != nil || !exists || !isUntouchedMapFile(raw) {
		return false, err
	}
	if dryRun {
		return true, nil
	}
	preserved, err := workspace.RemoveVerifiedFileInRoot(rh, canonRoot, rel, hash, maxObsidianNoteRead)
	return !preserved && err == nil, err
}

// listMapFiles returns the regular files of the map folder. A symlink there
// is an error, because it could lead writes out of the project.
func listMapFiles(rh *os.Root, mapDir string) (map[string]string, error) {
	out := map[string]string{}
	err := fs.WalkDir(rh.FS(), mapDir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", workspace.ErrSymlinkPath, p)
		}
		if d.Type().IsRegular() {
			out[p] = d.Name()
		}
		return nil
	})
	return out, err
}

// removeMapCards deletes the untouched cards of a project and the folders that
// become empty.
func removeMapCards(canonRoot, brainDir string, dryRun bool) (removed, kept int, err error) {
	mapDir := schema.BrainMapDirRel(brainDir)
	if _, err := resolveNoSymlink(canonRoot, mapDir); err != nil {
		return 0, 0, err
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return 0, 0, err
	}
	defer rh.Close()
	have, err := listMapFiles(rh, mapDir)
	if err != nil || len(have) == 0 {
		return 0, 0, err
	}
	for _, rel := range sortedKeys(have) {
		if path.Base(rel) == ".gitignore" {
			continue
		}
		ok, err := removeUntouchedMapFile(rh, canonRoot, rel, dryRun)
		if err != nil {
			return removed, kept, err
		}
		if ok {
			removed++
		} else {
			kept++
		}
	}
	if kept == 0 && !dryRun {
		if exists, raw, hash, err := readRootRegularFileWithBytes(rh, mapDir+"/.gitignore", 1024); err == nil && exists && string(raw) == "*\n" {
			_, _ = workspace.RemoveVerifiedFileInRoot(rh, canonRoot, mapDir+"/.gitignore", hash, 1024)
		}
		for _, d := range []string{"documents", "parts", "code", ""} {
			_ = rh.Remove(path.Join(mapDir, d)) // only succeeds when empty
		}
	}
	return removed, kept, nil
}
