package consistency

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

const (
	maxIngestInputPaths     = 128
	maxIngestWalkEntries    = 20000
	defaultIngestMaxFiles   = 32
	maxIngestMaxFiles       = 128
	maxIngestPageRawBytes   = 64 << 20 // 64 MiB per prepare page
	maxIngestBatchJSONBytes = 8 << 20  // 8 MiB batch apply payload cap
	maxIngestBatchItems     = 128
	maxIngestItemEvidences  = 32
	ingestTxFile            = "ingest-tx.json"
	ingestBackupsDir        = "ingest-backups"
)

// IngestPrepareOpts configures bounded multi-file / directory ingest package preparation.
type IngestPrepareOpts struct {
	MaxTokens int
	MaxFiles  int
	Offset    int
}

// IngestSource holds one extracted, sanitized source inside a multi-file IngestBatchPackage.
type IngestSource struct {
	SourcePath string        `json:"source_path"`
	Kind       string        `json:"kind"`
	SourceSHA  string        `json:"source_sha"`
	Chunks     []IngestChunk `json:"chunks"`
	Truncated  bool          `json:"truncated"`
}

// IngestBatchPackage is the token-bounded wire envelope for directory or multi-path `kn ingest --prepare`.
// Skipped counts aggregate filtered paths without ever leaking ignored or secret filenames.
type IngestBatchPackage struct {
	SchemaVersion   int            `json:"schema_version"`
	Sources         []IngestSource `json:"sources"`
	Skipped         map[string]int `json:"skipped,omitempty"`
	Truncated       bool           `json:"truncated"`
	NextOffset      int            `json:"next_offset,omitempty"`
	EstimatedTokens int            `json:"estimated_tokens"`
}

// IngestBatchApplyPayload validates and atomically writes multiple brain/wiki/*.md pages.
type IngestBatchApplyPayload struct {
	SchemaVersion int                  `json:"schema_version"`
	Items         []IngestApplyPayload `json:"items"`
}

func prettySerializedTokens(v any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil || len(b) == 0 {
		return 0
	}
	// Match emitJSON's exact stdout byte count (indented JSON + trailing '\n'): ceil(2*bytes/7).
	n := len(b) + 1
	return (2*n + 6) / 7
}

// IsRegularTargetFile reports whether targetRelPath resolves to a single non-symlink regular file inside projectRoot.
func IsRegularTargetFile(projectRoot, targetRelPath string) bool {
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return false
	}
	normRel := cleanSlash(targetRelPath)
	if normRel == "" || normRel == "." {
		return false
	}
	abs, err := security.SafeJoin(canonRoot, normRel)
	if err != nil {
		return false
	}
	lfi, err := os.Lstat(abs)
	return err == nil && lfi.Mode()&os.ModeSymlink == 0 && lfi.Mode().IsRegular()
}

// PrepareIngestSources walks one or more project-relative files or directories with os.OpenRoot,
// symlink rejection, fail-closed ignore filtering, deterministic lexical ordering, pagination,
// and strict pretty-JSON token budget accounting.
func PrepareIngestSources(projectRoot string, targets []string, opts IngestPrepareOpts) (IngestBatchPackage, error) {
	if len(targets) == 0 {
		return IngestBatchPackage{}, errors.New("at least one target path is required")
	}
	if len(targets) > maxIngestInputPaths {
		return IngestBatchPackage{}, fmt.Errorf("too many input paths (%d > %d)", len(targets), maxIngestInputPaths)
	}
	if opts.Offset < 0 {
		return IngestBatchPackage{}, errors.New("offset must be non-negative")
	}
	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4000
	} else if maxTokens > 16000 {
		maxTokens = 16000
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = defaultIngestMaxFiles
	} else if maxFiles > maxIngestMaxFiles {
		maxFiles = maxIngestMaxFiles
	}

	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return IngestBatchPackage{}, err
	}
	rh, err := os.OpenRoot(canonRoot)
	if err != nil {
		return IngestBatchPackage{}, err
	}
	defer rh.Close()

	matcher, err := workspace.NewIgnoreMatcherForRoot(rh, canonRoot, nil)
	if err != nil {
		return IngestBatchPackage{}, fmt.Errorf("load ignore matcher: %w", err)
	}

	skipped := map[string]int{}
	addSkip := func(reason string) { skipped[reason]++ }
	seen := map[string]bool{}
	var candidates []string
	walkedEntries := 0

	checkRelChainNoSymlink := func(rel string) error {
		if rel == "" || rel == "." {
			return nil
		}
		cur := canonRoot
		for _, seg := range strings.Split(rel, "/") {
			if seg == "" || seg == "." {
				continue
			}
			cur = filepath.Join(cur, seg)
			lfi, lerr := os.Lstat(cur)
			if lerr != nil {
				return lerr
			}
			if lfi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink rejected")
			}
		}
		return nil
	}

	var walkDir func(relDir string) error
	walkDir = func(relDir string) error {
		fsDir := "."
		if relDir != "" && relDir != "." {
			fsDir = relDir
		}
		entries, rerr := fs.ReadDir(rh.FS(), fsDir)
		if rerr != nil {
			addSkip("unreadable")
			return nil
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			walkedEntries++
			if walkedEntries > maxIngestWalkEntries {
				return fmt.Errorf("directory scan exceeded %d entries; pass a narrower target path", maxIngestWalkEntries)
			}
			name := ent.Name()
			rel := name
			if relDir != "" && relDir != "." {
				rel = relDir + "/" + name
			}
			lowName := strings.ToLower(name)
			activeBrainLow := strings.ToLower(schema.ActiveBrainDirOrDefault(canonRoot))
			if relDir == "" || relDir == "." {
				if lowName == ".git" || lowName == activeBrainLow {
					addSkip("ignored")
					continue
				}
			} else if lowName == ".git" {
				addSkip("ignored")
				continue
			}
			if ent.Type()&fs.ModeSymlink != 0 {
				addSkip("symlink")
				continue
			}
			isDir := ent.IsDir()
			if ierr := matcher.EnsurePath(rel); ierr != nil {
				addSkip("ignored")
				continue
			}
			if matcher.Match(rel, isDir) {
				addSkip("ignored")
				continue
			}
			if isDir {
				if err := walkDir(rel); err != nil {
					return err
				}
				continue
			}
			if !ent.Type().IsRegular() {
				addSkip("unsupported")
				continue
			}
			if !index.IsSupportedFile(rel) {
				addSkip("unsupported")
				continue
			}
			if !seen[rel] {
				seen[rel] = true
				candidates = append(candidates, rel)
			}
		}
		return nil
	}

	for _, rawTarget := range targets {
		normRel := cleanSlash(rawTarget)
		if normRel == "" {
			normRel = "."
		}
		if normRel != "." {
			safeTarget := normRel
			if sanitizeFields(&safeTarget) != nil {
				return IngestBatchPackage{}, fmt.Errorf("ingest target blocked by secret/injection filter")
			}
			if _, err := security.SafeJoin(canonRoot, normRel); err != nil {
				return IngestBatchPackage{}, sanitizeErr(err)
			}
			if err := checkRelChainNoSymlink(normRel); err != nil {
				return IngestBatchPackage{}, sanitizeErr(fmt.Errorf("target %q: %w", safeTarget, err))
			}
			lowTop := strings.ToLower(normRel)
			activeBrainLow := strings.ToLower(schema.ActiveBrainDirOrDefault(canonRoot))
			if lowTop == ".git" || strings.HasPrefix(lowTop, ".git/") || lowTop == activeBrainLow || strings.HasPrefix(lowTop, activeBrainLow+"/") {
				addSkip("ignored")
				continue
			}
		}
		var fi fs.FileInfo
		if normRel == "." {
			fi, err = os.Stat(canonRoot)
		} else {
			fi, err = rh.Stat(normRel)
		}
		if err != nil {
			return IngestBatchPackage{}, sanitizeErr(fmt.Errorf("stat target %q: %w", sanitizeCheckPath(rawTarget), err))
		}
		if fi.IsDir() {
			if normRel != "." {
				if ierr := matcher.EnsurePath(normRel); ierr != nil || matcher.Match(normRel, true) {
					addSkip("ignored")
					continue
				}
			}
			if err := walkDir(normRel); err != nil {
				return IngestBatchPackage{}, err
			}
			continue
		}
		if !fi.Mode().IsRegular() {
			addSkip("unsupported")
			continue
		}
		if ierr := matcher.EnsurePath(normRel); ierr != nil || matcher.Match(normRel, false) {
			addSkip("ignored")
			continue
		}
		if !index.IsSupportedFile(normRel) {
			addSkip("unsupported")
			continue
		}
		if !seen[normRel] {
			seen[normRel] = true
			candidates = append(candidates, normRel)
		}
	}

	sort.Strings(candidates)

	pkg := IngestBatchPackage{
		SchemaVersion: schema.SchemaVersion,
		Sources:       []IngestSource{},
	}
	if len(skipped) > 0 {
		pkg.Skipped = skipped
	}
	pkg.EstimatedTokens = maxTokens
	if minToks := prettySerializedTokens(pkg); minToks > maxTokens {
		return IngestBatchPackage{}, fmt.Errorf("max-tokens %d is smaller than minimum ingest envelope (%d)", maxTokens, minToks)
	}
	pkg.EstimatedTokens = 0

	var pageRawBytes int64
	includedCandidates := 0
	nextIdx := opts.Offset

	for idx := opts.Offset; idx < len(candidates); idx++ {
		if includedCandidates >= maxFiles {
			pkg.Truncated = true
			pkg.NextOffset = idx
			break
		}
		rel := candidates[idx]
		cleanRel := rel
		if sanitizeFields(&cleanRel) != nil {
			addSkip("sanitized")
			nextIdx = idx + 1
			continue
		}
		if err := checkRelChainNoSymlink(rel); err != nil {
			addSkip("symlink")
			nextIdx = idx + 1
			continue
		}
		exactRel, raw, rerr := workspace.ReadNonIgnoredRegularFile(rh, canonRoot, rel, extract.MaxDecompressedBytes, matcher)
		if rerr != nil {
			switch {
			case errors.Is(rerr, workspace.ErrSymlinkPath):
				addSkip("symlink")
			case errors.Is(rerr, workspace.ErrIgnoredPath):
				addSkip("ignored")
			case strings.Contains(rerr.Error(), "exceeds size limit"):
				addSkip("oversized")
			default:
				addSkip("unreadable")
			}
			nextIdx = idx + 1
			continue
		}
		if pageRawBytes > 0 && pageRawBytes+int64(len(raw)) > maxIngestPageRawBytes {
			pkg.Truncated = true
			pkg.NextOffset = idx
			break
		}
		pageRawBytes += int64(len(raw))
		canonSHA, _, _ := workspace.HashEvidenceBytes(exactRel, raw)
		fe, extErr := extract.ExtractBytes(exactRel, raw)
		if extErr != nil && len(fe.Passages) == 0 {
			addSkip("unreadable")
			nextIdx = idx + 1
			continue
		}
		src := IngestSource{
			SourcePath: cleanRel,
			Kind:       fe.Kind,
			SourceSHA:  canonSHA,
			Chunks:     []IngestChunk{},
		}
		for _, p := range fe.Passages {
			txt, head := p.Text, p.HeadingPath
			if sanitizeFields(&txt, &head) != nil || strings.TrimSpace(txt) == "" {
				continue
			}
			src.Chunks = append(src.Chunks, IngestChunk{
				Index:     len(src.Chunks) + 1,
				Heading:   head,
				LineStart: p.LineStart,
				LineEnd:   p.LineEnd,
				Page:      p.Page,
				Text:      txt,
			})
		}
		if len(src.Chunks) == 0 {
			addSkip("empty")
			nextIdx = idx + 1
			continue
		}

		// Try fitting full source into current page.
		tryFull := pkg
		tryFull.Sources = append(append([]IngestSource(nil), pkg.Sources...), src)
		tryFull.Truncated = idx+1 < len(candidates)
		if tryFull.Truncated {
			tryFull.NextOffset = idx + 1
		}
		tryFull.EstimatedTokens = maxTokens
		if len(skipped) > 0 {
			tryFull.Skipped = skipped
		}
		if toks := prettySerializedTokens(tryFull); toks <= maxTokens {
			pkg.Sources = tryFull.Sources
			pkg.EstimatedTokens = toks
			includedCandidates++
			nextIdx = idx + 1
			continue
		}

		// If current page already has at least one source, close page cleanly before this source.
		if len(pkg.Sources) > 0 {
			pkg.Truncated = true
			pkg.NextOffset = idx
			break
		}

		// Single source exceeds empty page budget: pack as many chunks as fit and prefix-trim the last chunk.
		partial := IngestSource{
			SourcePath: src.SourcePath,
			Kind:       src.Kind,
			SourceSHA:  src.SourceSHA,
			Truncated:  true,
		}
		for _, ch := range src.Chunks {
			tryPartial := pkg
			trySrc := partial
			trySrc.Chunks = append(append([]IngestChunk(nil), partial.Chunks...), ch)
			tryPartial.Sources = []IngestSource{trySrc}
			tryPartial.Truncated = idx+1 < len(candidates)
			if tryPartial.Truncated {
				tryPartial.NextOffset = idx + 1
			}
			tryPartial.EstimatedTokens = maxTokens
			if len(skipped) > 0 {
				tryPartial.Skipped = skipped
			}
			if toks := prettySerializedTokens(tryPartial); toks <= maxTokens {
				partial.Chunks = trySrc.Chunks
				continue
			}
			// Binary-shrink the boundary chunk text to fit strictly within maxTokens.
			txt := ch.Text
			lo, hi := 0, len(txt)
			best := ""
			for lo <= hi {
				mid := (lo + hi) / 2
				if mid < 32 {
					lo = mid + 1
					continue
				}
				cand := ch
				cand.Text = trimExcerpt(txt, mid)
				trySrc.Chunks[len(trySrc.Chunks)-1] = cand
				tryPartial.Sources = []IngestSource{trySrc}
				if prettySerializedTokens(tryPartial) <= maxTokens {
					best = cand.Text
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			if best != "" {
				ch.Text = best
				partial.Chunks = append(partial.Chunks, ch)
			}
			break
		}
		if len(partial.Chunks) == 0 {
			return IngestBatchPackage{}, fmt.Errorf("max-tokens %d too small to fit even a prefix of %q", maxTokens, src.SourcePath)
		}
		pkg.Sources = []IngestSource{partial}
		includedCandidates++
		nextIdx = idx + 1
		if nextIdx < len(candidates) {
			pkg.Truncated = true
			pkg.NextOffset = nextIdx
		}
		break
	}

	if !pkg.Truncated && nextIdx < len(candidates) {
		pkg.Truncated = true
		pkg.NextOffset = nextIdx
	}
	if len(skipped) > 0 {
		pkg.Skipped = skipped
	}
	// Converge EstimatedTokens on exact final serialized output (handles digit width of EstimatedTokens itself).
	pkg.EstimatedTokens = prettySerializedTokens(pkg)
	for i := 0; i < 3; i++ {
		next := prettySerializedTokens(pkg)
		if next == pkg.EstimatedTokens {
			break
		}
		pkg.EstimatedTokens = next
	}
	return pkg, nil
}

type ingestTxEntry struct {
	TargetRel string `json:"target_rel"`
	Existed   bool   `json:"existed"`
	PreHash   string `json:"pre_hash,omitempty"`
	PostHash  string `json:"post_hash"`
	Perm      uint32 `json:"perm"`
}

type ingestTxRecord struct {
	RetainPrevious bool            `json:"retain_previous,omitempty"`
	SchemaVersion  int             `json:"schema_version"`
	ProjectRoot    string          `json:"project_root"`
	Committed      bool            `json:"committed"`
	Entries        []ingestTxEntry `json:"entries"`
}

var ingestRemoveTxFn = os.Remove
var ingestBeforeWriteHookFn func(targetAbs string, data []byte, perm os.FileMode) error

func isValidHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func validateWikiTargetInRoot(resolvedRoot, wikiRoot, targetRel string) (string, string, error) {
	brainDir := schema.DefaultBrainDir
	if strings.EqualFold(filepath.Base(filepath.Dir(filepath.Clean(wikiRoot))), schema.LegacyBrainDir) {
		brainDir = schema.LegacyBrainDir
	}
	wikiRel := schema.BrainWikiRel(brainDir)
	wikiPrefix := wikiRel + "/"
	normTarget := cleanSlash(targetRel)
	// Require exact lowercase "<brainDir>/wiki/" prefix so validated targetAbs and published normTarget
	// are guaranteed to refer to the exact same path on both case-sensitive and case-insensitive volumes.
	if !strings.HasPrefix(normTarget, wikiPrefix) || len(normTarget) <= len(wikiPrefix) {
		return "", "", fmt.Errorf("target_rel %q escapes %s", targetRel, wikiPrefix)
	}
	if !strings.HasSuffix(strings.ToLower(normTarget), ".md") {
		return "", "", fmt.Errorf("target_rel %q must be a .md file", targetRel)
	}
	for _, seg := range []string{brainDir, filepath.Join(brainDir, "wiki")} {
		if lfi, lerr := os.Lstat(filepath.Join(resolvedRoot, seg)); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("%s must not be a symlink", seg)
		}
	}
	subRel := normTarget[len(wikiPrefix):]
	targetAbs, err := security.SafeJoin(wikiRoot, subRel)
	if err != nil {
		return "", "", err
	}
	cur := wikiRoot
	for _, seg := range strings.Split(subRel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		if lfi, lerr := os.Lstat(cur); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("target path %q traverses symlink", normTarget)
		}
	}
	// On Windows, always expand any existing 8.3 short-name ancestor or target segment
	// (including custom fsutil short names that need not contain '~') before ignore and collision checks.
	if runtime.GOOS == "windows" {
		checkPath := normTarget
		var tail []string
		for checkPath != "" && checkPath != "." {
			if _, serr := os.Lstat(filepath.Join(resolvedRoot, filepath.FromSlash(checkPath))); serr == nil {
				exp, eerr := workspace.ExpandExistingPathInRoot(resolvedRoot, checkPath)
				if eerr != nil {
					return "", "", fmt.Errorf("expand short target path %q: %w", normTarget, eerr)
				}
				for i := len(tail) - 1; i >= 0; i-- {
					exp += "/" + tail[i]
				}
				normTarget = cleanSlash(exp)
				if !strings.HasPrefix(strings.ToLower(normTarget), wikiPrefix) || len(normTarget) <= len(wikiPrefix) || !strings.HasSuffix(strings.ToLower(normTarget), ".md") {
					return "", "", fmt.Errorf("expanded target_rel %q escapes %s", normTarget, wikiPrefix)
				}
				normTarget = wikiPrefix + normTarget[len(wikiPrefix):]
				targetAbs, err = security.SafeJoin(wikiRoot, normTarget[len(wikiPrefix):])
				if err != nil {
					return "", "", err
				}
				break
			}
			tail = append(tail, path.Base(checkPath))
			checkPath = path.Dir(checkPath)
		}
	}
	return normTarget, targetAbs, nil
}

const maxIngestTxBytes = 2 << 20 // 2 MiB bounded reader cap shared by ingest recovery and deinit validation

// readAndValidateIngestTx parses and validates <stateDir>/ingest-tx.json using bounded, symlink-safe
// full-schema validation shared by both ingest crash recovery and `kn deinit --apply`.
func readAndValidateIngestTx(resolvedRoot, stateDir string) (*ingestTxRecord, string, bool, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, "", false, nil
	}
	txPath := filepath.Join(stateDir, ingestTxFile)
	lfi, lerr := os.Lstat(txPath)
	if errors.Is(lerr, os.ErrNotExist) {
		return nil, txPath, false, nil
	}
	if lerr != nil {
		return nil, txPath, false, fmt.Errorf("stat ingest recovery journal %q: %w", txPath, lerr)
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, txPath, false, fmt.Errorf("non-regular ingest recovery journal at %q", txPath)
	}
	if lfi.Size() > maxIngestTxBytes {
		return nil, txPath, false, fmt.Errorf("ingest recovery journal %q exceeds %d bytes", txPath, maxIngestTxBytes)
	}
	f, err := os.Open(txPath)
	if err != nil {
		return nil, txPath, false, fmt.Errorf("open ingest recovery journal %q: %w", txPath, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		return nil, txPath, false, fmt.Errorf("ingest recovery journal identity changed at %q", txPath)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxIngestTxBytes+1))
	if err != nil {
		return nil, txPath, false, fmt.Errorf("read ingest recovery journal %q: %w", txPath, err)
	}
	if int64(len(raw)) > maxIngestTxBytes {
		return nil, txPath, false, fmt.Errorf("ingest recovery journal %q exceeds %d bytes", txPath, maxIngestTxBytes)
	}
	var tx ingestTxRecord
	if err := json.Unmarshal(raw, &tx); err != nil {
		return nil, txPath, false, fmt.Errorf("corrupt ingest recovery journal %q (refusing to discard): %w", txPath, err)
	}
	if tx.SchemaVersion != schema.SchemaVersion {
		return nil, txPath, false, fmt.Errorf("unsupported ingest recovery journal schema_version %d", tx.SchemaVersion)
	}
	if strings.TrimSpace(tx.ProjectRoot) == "" || !workspace.SameCanonicalRoot(tx.ProjectRoot, resolvedRoot) {
		return nil, txPath, false, fmt.Errorf("ingest recovery journal project_root %q does not match %q", tx.ProjectRoot, resolvedRoot)
	}
	if len(tx.Entries) == 0 || len(tx.Entries) > maxIngestBatchItems {
		return nil, txPath, false, fmt.Errorf("ingest recovery journal has invalid entry count %d", len(tx.Entries))
	}
	brainDir, berr := schema.ResolveBrainDir(resolvedRoot)
	if berr != nil {
		return nil, txPath, false, berr
	}
	wikiRel := schema.BrainWikiRel(brainDir)
	wikiPrefix := wikiRel + "/"
	wikiRoot := filepath.Join(resolvedRoot, brainDir, "wiki")
	for i, e := range tx.Entries {
		norm := cleanSlash(e.TargetRel)
		entryBrainDir := brainDir
		entryPrefix := wikiPrefix
		entryWikiRoot := wikiRoot
		// Allow recovery of pre-upgrade legacy brain/wiki/ journal entries when active dir defaults to .brain.
		if !strings.HasPrefix(norm, entryPrefix) && brainDir == schema.DefaultBrainDir && strings.HasPrefix(norm, "brain/wiki/") {
			entryBrainDir = schema.LegacyBrainDir
			entryPrefix = "brain/wiki/"
			entryWikiRoot = filepath.Join(resolvedRoot, schema.LegacyBrainDir, "wiki")
		}
		_ = entryBrainDir
		if !strings.HasPrefix(norm, entryPrefix) || len(norm) <= len(entryPrefix) || !strings.HasSuffix(strings.ToLower(norm), ".md") || hasTraversalSegment(norm) {
			return nil, txPath, false, fmt.Errorf("ingest recovery journal entry[%d] has invalid target_rel %q", i, e.TargetRel)
		}
		if _, jerr := security.SafeJoin(entryWikiRoot, norm[len(entryPrefix):]); jerr != nil {
			return nil, txPath, false, fmt.Errorf("ingest recovery journal entry[%d] escapes %s: %w", i, entryPrefix, jerr)
		}
		if !isValidHexSHA256(strings.ToLower(strings.TrimSpace(e.PostHash))) {
			return nil, txPath, false, fmt.Errorf("ingest recovery journal entry[%d] has invalid post_hash", i)
		}
		if e.Existed && !isValidHexSHA256(strings.ToLower(strings.TrimSpace(e.PreHash))) {
			return nil, txPath, false, fmt.Errorf("ingest recovery journal entry[%d] has invalid pre_hash", i)
		}
	}
	return &tx, txPath, true, nil
}

func hasTraversalSegment(relSlash string) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// ValidateIngestTxForDeinit verifies that no uncommitted, corrupt, mismatched, or symlinked
// <stateDir>/ingest-tx.json exists before `kn deinit --apply` removes runtime state or backups.
func ValidateIngestTxForDeinit(canonRoot, stateDir string) error {
	tx, txPath, exists, err := readAndValidateIngestTx(canonRoot, stateDir)
	if err != nil {
		return fmt.Errorf("refusing deinit --apply: %w", err)
	}
	if !exists {
		return nil
	}
	if !tx.Committed {
		return fmt.Errorf("refusing deinit --apply while uncommitted ingest recovery journal exists at %q (run kn ingest --apply or inspect wiki dir first)", txPath)
	}
	if tx.RetainPrevious {
		return errors.New("pending wiki backup finalization: run kn sync before deinit")
	}
	return nil
}

// recoverInterruptedIngestTx reconciles any incomplete <stateDir>/ingest-tx.json left by a prior
// hard crash (SIGKILL), re-binding every target strictly under resolvedRoot/<brainDir>/wiki/ with full
// symlink-chain verification and rolling back ONLY files whose on-disk SHA-256 still matches post_hash.
func recoverInterruptedIngestTx(resolvedRoot, stateDir string) error {
	tx, txPath, exists, err := readAndValidateIngestTx(resolvedRoot, stateDir)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if tx.Committed {
		if err := finishWikiCommit(stateDir, txPath, tx); err != nil {
			return err
		}
		if _, err := os.Lstat(txPath); !errors.Is(err, os.ErrNotExist) {
			return errors.New("previous committed wiki journal could not be removed")
		}
		return nil
	}
	brainDir, berr := schema.ResolveBrainDir(resolvedRoot)
	if berr != nil {
		return berr
	}
	if len(tx.Entries) > 0 && strings.HasPrefix(cleanSlash(tx.Entries[0].TargetRel), "brain/wiki/") {
		brainDir = schema.LegacyBrainDir
	}
	wikiRel := schema.BrainWikiRel(brainDir)
	wikiRoot, err := security.SafeJoin(resolvedRoot, wikiRel)
	if err != nil {
		return err
	}
	expectedWiki := filepath.Join(resolvedRoot, brainDir, "wiki")
	if !sameLocalPath(wikiRoot, expectedWiki) {
		return fmt.Errorf("%s redirects outside expected directory during recovery", wikiRel)
	}
	rootHandle, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return fmt.Errorf("open project root during ingest recovery: %w", err)
	}
	defer rootHandle.Close()
	var errs []error
	ioErr := false
	for i := len(tx.Entries) - 1; i >= 0; i-- {
		e := tx.Entries[i]
		normRel, _, verr := validateWikiTargetInRoot(resolvedRoot, wikiRoot, e.TargetRel)
		if verr != nil {
			ioErr = true
			errs = append(errs, fmt.Errorf("ingest recovery entry[%d]: %w", i, verr))
			continue
		}
		if e.Existed {
			bak, berr := readPrevious(stateDir, e.PreHash)
			if berr != nil {
				ioErr = true
				errs = append(errs, fmt.Errorf("ingest recovery backup missing for %q", normRel))
				continue
			}
			perm := os.FileMode(e.Perm)
			if perm == 0 {
				perm = 0o644
			}
			// Verify live file via rootHandle and restore ONLY if its live SHA still matches e.PostHash.
			_, f, _, oerr := workspace.OpenNonIgnoredRegularFile(rootHandle, resolvedRoot, normRel, extract.MaxDecompressedBytes, nil)
			if errors.Is(oerr, os.ErrNotExist) {
				continue
			}
			if oerr != nil {
				ioErr = true
				errs = append(errs, fmt.Errorf("ingest recovery open %q: %w", normRel, oerr))
				continue
			}
			cur, rerr := io.ReadAll(io.LimitReader(f, extract.MaxDecompressedBytes+1))
			_ = f.Close()
			if rerr != nil {
				ioErr = true
				errs = append(errs, rerr)
				continue
			}
			if curHash := sha256HexBytes(cur); curHash != e.PostHash {
				// Edited since the interrupted batch. Keep that edit, and keep
				// the page from before the batch as its previous version.
				if curHash != e.PreHash {
					if kerr := retainPrevious(stateDir, e.TargetRel, bak); kerr != nil {
						ioErr = true
						errs = append(errs, fmt.Errorf("keep previous version of %q: %w", normRel, kerr))
					}
				}
				continue
			}
			if werr := workspace.WriteFileAtomicInRoot(rootHandle, resolvedRoot, normRel, bak, perm, false, e.PostHash); werr != nil {
				ioErr = true
				errs = append(errs, werr)
			}
		} else {
			if _, rerr := workspace.RemoveVerifiedFileInRoot(rootHandle, resolvedRoot, normRel, e.PostHash, extract.MaxDecompressedBytes); rerr != nil {
				ioErr = true
				errs = append(errs, rerr)
			}
		}
	}
	if !ioErr {
		if rerr := ingestRemoveTxFn(txPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("clear recovered ingest journal: %w", rerr))
		} else {
			_ = os.RemoveAll(filepath.Join(stateDir, ingestBackupsDir))
		}
	}
	return errors.Join(errs...)
}

// AppliedIngestTarget describes a wiki file written by ApplyIngestBatchLockedDetailed
// together with its exact plan-time written SHA-256 so callers never re-read from disk.
type AppliedIngestTarget struct {
	AbsPath string
	RelPath string
	SHA256  string
}

// ApplyIngestBatch accepts EITHER a legacy single IngestApplyPayload object OR a batch
// IngestBatchApplyPayload ({"schema_version":2,"items":[...]}).
func ApplyIngestBatch(projectRoot string, payload []byte) ([]string, error) {
	return ApplyIngestBatchLocked(projectRoot, "", payload)
}

// ApplyIngestBatchLocked executes ApplyIngestBatch serialized by canonical lock order
// (project lifecycle.lock -> <stateDir>/ingest.lock) with a project-bound durable recovery
// journal (<stateDir>/ingest-tx.json), explicit commit boundary, post-hash guarded rollback,
// and surfaced rollback errors.
func ApplyIngestBatchLocked(projectRoot, stateDir string, payload []byte) ([]string, error) {
	detailed, err := ApplyIngestBatchLockedDetailed(projectRoot, stateDir, payload)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(detailed))
	for i, t := range detailed {
		out[i] = t.AbsPath
	}
	return out, nil
}

// ApplyIngestBatchLockedDetailed acquires project lifecycle.lock, runs ApplyIngestBatchPreLockedDetailed,
// and returns each written target along with its exact plan-time SHA-256 digest.
func ApplyIngestBatchLockedDetailed(projectRoot, stateDir string, payload []byte) ([]AppliedIngestTarget, error) {
	resolvedRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve project root: %w", err)
	}
	if strings.TrimSpace(stateDir) != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create ingest state dir: %w", err)
		}
		unlockLife, lerr := workspace.AcquireProjectLifecycleLock(stateDir, resolvedRoot)
		if lerr != nil {
			return nil, fmt.Errorf("acquire project lifecycle lock: %w", lerr)
		}
		defer unlockLife()
	}
	return ApplyIngestBatchPreLockedDetailed(resolvedRoot, stateDir, payload)
}

// ApplyIngestBatchPreLockedDetailed executes ApplyIngestBatch while the caller already holds
// project lifecycle.lock (for example, `kn ingest --apply` keeping lifecycle.lock held across
// both wiki file publication and incremental index verification against concurrent `deinit`).
func ApplyIngestBatchPreLockedDetailed(projectRoot, stateDir string, payload []byte) ([]AppliedIngestTarget, error) {
	return ApplyIngestWithReplacement(projectRoot, stateDir, payload, "")
}

// ApplyIngestWithReplacement requires the same lifecycle lock as
// ApplyIngestBatchPreLockedDetailed. replace is an explicit CLI-only choice.
func ApplyIngestWithReplacement(projectRoot, stateDir string, payload []byte, replace string) ([]AppliedIngestTarget, error) {
	if replace != "" && (stateDir == "" || hasTraversalSegment(filepath.ToSlash(replace)) || cleanSlash(replace) != filepath.ToSlash(replace)) {
		return nil, errors.New("invalid replacement path")
	}
	if len(payload) == 0 {
		return nil, errors.New("empty ingest payload")
	}
	if len(payload) > maxIngestBatchJSONBytes {
		return nil, fmt.Errorf("ingest payload exceeds %d-byte limit", maxIngestBatchJSONBytes)
	}
	var probe struct {
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return nil, fmt.Errorf("invalid ingest payload JSON: %w", err)
	}

	resolvedRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve project root: %w", err)
	}
	if strings.TrimSpace(stateDir) != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create ingest state dir: %w", err)
		}
		unlockIngest, ierr := workspace.AcquireLock(filepath.Join(stateDir, "ingest.lock"), 5*time.Second)
		if ierr != nil {
			return nil, fmt.Errorf("acquire ingest lock: %w", ierr)
		}
		defer unlockIngest()
		if rerr := recoverInterruptedIngestTx(resolvedRoot, stateDir); rerr != nil {
			return nil, fmt.Errorf("recover prior interrupted ingest batch: %w", rerr)
		}
	}

	var batch IngestBatchApplyPayload
	// Older single-page writers can serialize an absent list as null.
	if string(bytes.TrimSpace(probe.Items)) == "null" {
		probe.Items = nil
	}
	if len(probe.Items) == 0 {
		var item IngestApplyPayload
		if err := json.Unmarshal(payload, &item); err != nil {
			return nil, fmt.Errorf("invalid ingest item: %w", err)
		}
		batch.SchemaVersion = item.SchemaVersion
		batch.Items = []IngestApplyPayload{item}
	} else if err := json.Unmarshal(payload, &batch); err != nil {
		return nil, fmt.Errorf("invalid batch ingest payload: %w", err)
	}
	if batch.SchemaVersion != schema.SchemaVersion && batch.SchemaVersion != IngestApplyVersion {
		return nil, fmt.Errorf("unsupported ingest schema_version %d", batch.SchemaVersion)
	}
	if len(batch.Items) == 0 {
		return nil, errors.New("batch ingest payload requires at least one item")
	}
	if len(batch.Items) > maxIngestBatchItems {
		return nil, fmt.Errorf("batch ingest payload exceeds %d-item limit", maxIngestBatchItems)
	}
	// An omitted v3 item version inherits its envelope. An explicit zero
	// or null is ambiguous. Preserve legacy v2 writers that serialized zero.
	if batch.SchemaVersion == IngestApplyVersion && len(probe.Items) > 0 {
		var versions []struct {
			Version json.RawMessage `json:"schema_version"`
		}
		if err := json.Unmarshal(probe.Items, &versions); err != nil || len(versions) != len(batch.Items) {
			return nil, errors.New("invalid batch item versions")
		}
		for i, item := range versions {
			if len(item.Version) != 0 && batch.Items[i].SchemaVersion != batch.SchemaVersion {
				return nil, fmt.Errorf("item[%d]: version must match batch schema_version", i)
			}
		}
	}

	brainDir, berr := schema.ResolveBrainDir(resolvedRoot)
	if berr != nil {
		return nil, berr
	}
	wikiRel := schema.BrainWikiRel(brainDir)
	for _, seg := range []string{brainDir, filepath.Join(brainDir, "wiki")} {
		if lfi, lerr := os.Lstat(filepath.Join(resolvedRoot, seg)); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s must not be a symlink", seg)
		}
	}
	wikiRoot, err := security.SafeJoin(resolvedRoot, wikiRel)
	if err != nil {
		return nil, err
	}
	expectedWiki := filepath.Join(resolvedRoot, brainDir, "wiki")
	if !sameLocalPath(wikiRoot, expectedWiki) {
		return nil, fmt.Errorf("%s redirects outside expected directory", wikiRel)
	}
	rhTarget, rhErr := os.OpenRoot(resolvedRoot)
	if rhErr != nil {
		return nil, fmt.Errorf("open project root for target policy: %w", rhErr)
	}
	defer rhTarget.Close()
	targetMatcher, merr := workspace.NewIgnoreMatcherForRoot(rhTarget, resolvedRoot, []string{wikiRel + "/.probe"})
	if merr != nil {
		return nil, fmt.Errorf("load ignore matcher for ingest targets: %w", merr)
	}

	type plannedWrite struct {
		normRel   string
		targetAbs string
		doc       []byte
		postHash  string
	}
	plans := make([]plannedWrite, 0, len(batch.Items))
	seenNorm := map[string]bool{}
	seenDirs := map[string]bool{}

	for idx, in := range batch.Items {
		if in.SchemaVersion != 0 && in.SchemaVersion != batch.SchemaVersion {
			return nil, fmt.Errorf("item[%d]: invalid schema_version %d", idx, in.SchemaVersion)
		}
		if len(in.Evidence) == 0 {
			return nil, fmt.Errorf("item[%d]: at least one evidence entry is required", idx)
		}
		if len(in.Evidence) > maxIngestItemEvidences {
			return nil, fmt.Errorf("item[%d]: evidence count exceeds limit (%d)", idx, maxIngestItemEvidences)
		}
		if err := sanitizeFields(&in.TargetRelPath, &in.Title, &in.Kind, &in.Body); err != nil {
			return nil, fmt.Errorf("item[%d]: %w", idx, err)
		}
		if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Body) == "" {
			return nil, fmt.Errorf("item[%d]: title and body are required", idx)
		}
		normTarget, targetAbs, verr := validateWikiTargetInRoot(resolvedRoot, wikiRoot, cleanSlash(in.TargetRelPath))
		if verr != nil {
			return nil, fmt.Errorf("item[%d]: %w", idx, verr)
		}
		if ierr := targetMatcher.EnsurePath(normTarget); ierr != nil {
			return nil, fmt.Errorf("item[%d]: load ignore rules for %q: %w", idx, normTarget, ierr)
		}
		if targetMatcher.Match(normTarget, false) {
			return nil, fmt.Errorf("item[%d]: target_rel_path %q is excluded by active ignore rules", idx, normTarget)
		}
		key := normTarget
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			key = strings.ToLower(normTarget)
		}
		if seenNorm[key] || seenDirs[key] {
			return nil, fmt.Errorf("item[%d]: duplicate or colliding target_rel_path %q", idx, normTarget)
		}
		// Reject file/dir path collisions within the same batch (e.g. a.md and a.md/b.md).
		for dir := filepath.ToSlash(filepath.Dir(key)); dir != "." && dir != "" && dir != wikiRel; dir = filepath.ToSlash(filepath.Dir(dir)) {
			if seenNorm[dir] {
				return nil, fmt.Errorf("item[%d]: target_rel_path %q collides with file path %q", idx, normTarget, dir)
			}
			seenDirs[dir] = true
		}
		seenNorm[key] = true

		for j := range in.Evidence {
			ev := &in.Evidence[j]
			if err := sanitizeFields(&ev.Path, &ev.Excerpt, &ev.SHA256); err != nil {
				return nil, fmt.Errorf("item[%d].evidence[%d]: %w", idx, j, err)
			}
			if strings.TrimSpace(ev.SHA256) == "" || strings.TrimSpace(ev.Excerpt) == "" {
				return nil, fmt.Errorf("item[%d].evidence[%d]: sha256 and excerpt are required in batch mode", idx, j)
			}
			if err := checkEvidence(resolvedRoot, ev.Path, ev.LineStart, ev.LineEnd, ev.Page, ev.SHA256, ev.Excerpt); err != nil {
				return nil, fmt.Errorf("item[%d].evidence[%d]: %w", idx, j, err)
			}
		}

		fm, err := yaml.Marshal(map[string]any{
			"schema_version": schema.SchemaVersion,
			"title":          strings.TrimSpace(in.Title),
			"kind":           strings.TrimSpace(in.Kind),
			"evidence":       in.Evidence,
		})
		if err != nil {
			return nil, fmt.Errorf("item[%d]: marshal frontmatter: %w", idx, err)
		}
		doc := []byte(fmt.Sprintf("---\n%s---\n\n# %s\n\n%s\n", string(fm), strings.TrimSpace(in.Title), strings.TrimSpace(in.Body)))
		doc = sealWiki(doc)
		plans = append(plans, plannedWrite{normRel: normTarget, targetAbs: targetAbs, doc: doc, postHash: sha256HexBytes(doc)})
	}

	// Phase 2: Capture all pre-images up front and persist durable recovery intent (when stateDir set)
	// BEFORE writing a single wiki file.
	type writtenSnap struct {
		unchanged bool
		rel       string
		abs       string
		existed   bool
		raw       []byte
		preHash   string
		postHash  string
		perm      os.FileMode
	}
	preSnaps := make([]writtenSnap, len(plans))
	matchReplace := replace == ""
	var conflicts []string
	tx := ingestTxRecord{
		RetainPrevious: true,
		SchemaVersion:  schema.SchemaVersion,
		ProjectRoot:    resolvedRoot,
		Committed:      false,
		Entries:        make([]ingestTxEntry, 0, len(plans)),
	}
	for i, p := range plans {
		snap := writtenSnap{rel: p.normRel, abs: p.targetAbs, postHash: p.postHash, perm: 0o644}
		// Open pre-image strictly via OpenNonIgnoredRegularFile so directories, symlinks, FIFOs,
		// and device nodes are rejected BEFORE Open (preventing FIFO hangs while holding lifecycle lock).
		_, preF, preFI, preErr := workspace.OpenNonIgnoredRegularFile(rhTarget, resolvedRoot, p.normRel, extract.MaxDecompressedBytes, targetMatcher)
		if preErr == nil {
			raw, rerr := io.ReadAll(io.LimitReader(preF, extract.MaxDecompressedBytes+1))
			_ = preF.Close()
			if rerr != nil {
				return nil, rerr
			}
			if int64(len(raw)) > extract.MaxDecompressedBytes {
				return nil, fmt.Errorf("existing target %q exceeds %d-byte limit", p.normRel, extract.MaxDecompressedBytes)
			}
			snap.existed, snap.raw, snap.preHash = true, raw, sha256HexBytes(raw)
			if preFI != nil && preFI.Mode().Perm() != 0 {
				snap.perm = preFI.Mode().Perm()
			}
		} else if !errors.Is(preErr, os.ErrNotExist) {
			return nil, preErr
		}
		allowed := replace != "" && p.normRel == filepath.ToSlash(replace)
		matchReplace = matchReplace || allowed
		decision, derr := planWikiWrite(snap.raw, p.doc, snap.existed, allowed)
		if errors.Is(derr, errWikiConflict) {
			conflicts = append(conflicts, p.normRel)
			continue
		}
		if derr != nil {
			return nil, fmt.Errorf("wiki target %q: %w", p.normRel, derr)
		}
		if decision == unchangedWiki {
			snap.unchanged = true
			preSnaps[i] = snap
			continue
		}
		preSnaps[i] = snap
		tx.Entries = append(tx.Entries, ingestTxEntry{
			TargetRel: snap.rel,
			Existed:   snap.existed,
			PreHash:   snap.preHash,
			PostHash:  snap.postHash,
			Perm:      uint32(snap.perm),
		})
	}
	if !matchReplace {
		return nil, errors.New("--replace must identify one existing payload target")
	}
	if len(conflicts) > 0 {
		return nil, fmt.Errorf("%w: review changes before replacing %q", errWikiConflict, conflicts)
	}
	txPath := ""
	saveIngestTx := func() error {
		if txPath == "" {
			return nil
		}
		txBytes, merr := json.MarshalIndent(tx, "", "  ")
		if merr != nil {
			return merr
		}
		return workspace.WriteFileAtomic(txPath, append(txBytes, '\n'), 0o600)
	}
	if strings.TrimSpace(stateDir) != "" && len(tx.Entries) > 0 {
		var staged []string
		discardStaged := func() {
			// No recovery journal yet. Only discard files this attempt staged.
			if len(staged) == 0 {
				return
			}
			dir := filepath.Join(stateDir, ingestBackupsDir)
			if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return
			}
			for _, name := range staged {
				_ = os.Remove(filepath.Join(dir, name))
			}
			_ = os.Remove(dir)
		}
		for _, snap := range preSnaps {
			if !snap.existed || snap.unchanged {
				continue
			}
			if err := stagePrevious(stateDir, snap.rel, snap.preHash, snap.raw); err != nil {
				discardStaged()
				return nil, fmt.Errorf("persist ingest backup: %w", err)
			}
			staged = append(staged, snap.preHash+".bak")
		}
		txPath = filepath.Join(stateDir, ingestTxFile)
		if werr := saveIngestTx(); werr != nil {
			discardStaged()
			return nil, fmt.Errorf("persist ingest recovery tx: %w", werr)
		}
	}

	var written []writtenSnap
	rollback := func(cause error) error {
		var errs []error
		errs = append(errs, cause)
		ioErr := false
		for i := len(written) - 1; i >= 0; i-- {
			s := written[i]
			if s.existed {
				_, f, _, oerr := workspace.OpenNonIgnoredRegularFile(rhTarget, resolvedRoot, s.rel, extract.MaxDecompressedBytes, nil)
				if errors.Is(oerr, os.ErrNotExist) {
					continue
				}
				if oerr != nil {
					ioErr = true
					errs = append(errs, fmt.Errorf("rollback cannot verify hash for %q: %w", s.rel, oerr))
					continue
				}
				cur, rerr := io.ReadAll(io.LimitReader(f, extract.MaxDecompressedBytes+1))
				_ = f.Close()
				if rerr != nil {
					ioErr = true
					errs = append(errs, fmt.Errorf("rollback cannot verify hash for %q: %w", s.rel, rerr))
					continue
				}
				if sha256HexBytes(cur) != s.postHash {
					errs = append(errs, fmt.Errorf("rollback preserved intervening edit at %q", s.rel))
					if txPath != "" {
						if kerr := retainPrevious(stateDir, s.rel, s.raw); kerr != nil {
							ioErr = true
							errs = append(errs, fmt.Errorf("keep previous version of %q: %w", s.rel, kerr))
						}
					}
					continue
				}
				if rerr := workspace.WriteFileAtomicInRoot(rhTarget, resolvedRoot, s.rel, s.raw, s.perm, false, s.postHash); rerr != nil {
					ioErr = true
					errs = append(errs, fmt.Errorf("rollback restore %q: %w", s.rel, rerr))
				}
			} else {
				preserved, rerr := workspace.RemoveVerifiedFileInRoot(rhTarget, resolvedRoot, s.rel, s.postHash, extract.MaxDecompressedBytes)
				if rerr != nil {
					ioErr = true
					errs = append(errs, fmt.Errorf("rollback remove %q: %w", s.rel, rerr))
				} else if preserved {
					errs = append(errs, fmt.Errorf("rollback preserved intervening edit at %q", s.rel))
				}
			}
		}
		if !ioErr && txPath != "" {
			if rerr := ingestRemoveTxFn(txPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("clear rolled-back ingest journal: %w", rerr))
			} else {
				_ = os.RemoveAll(filepath.Join(stateDir, ingestBackupsDir))
			}
		}
		return errors.Join(errs...)
	}

	targets := make([]AppliedIngestTarget, 0, len(plans))
	for i, p := range plans {
		snap := preSnaps[i]
		if snap.unchanged {
			targets = append(targets, AppliedIngestTarget{AbsPath: p.targetAbs, RelPath: p.normRel, SHA256: snap.preHash})
			continue
		}
		if ingestBeforeWriteHookFn != nil {
			if herr := ingestBeforeWriteHookFn(p.targetAbs, p.doc, snap.perm); herr != nil {
				return nil, rollback(herr)
			}
		}
		// Publish strictly via kernel-bound parent directory FD (atomic parentRoot.Link createOnly
		// for new targets; pre-hash + handle-resolved ignore policy re-verified right before rename).
		if err := workspace.WriteFileAtomicInRootChecked(rhTarget, resolvedRoot, p.normRel, p.doc, snap.perm, !snap.existed, snap.preHash, targetMatcher); err != nil {
			return nil, rollback(err)
		}
		written = append(written, snap)
		targets = append(targets, AppliedIngestTarget{
			AbsPath: p.targetAbs,
			RelPath: p.normRel,
			SHA256:  p.postHash,
		})
	}
	// Phase 4: Durably mark committed BEFORE deleting the journal so a transient delete failure
	// or crash never causes the next invocation to roll back an already-committed batch.
	if txPath != "" {
		tx.Committed = true
		if cerr := saveIngestTx(); cerr != nil {
			tx.Committed = false
			return nil, rollback(fmt.Errorf("mark ingest tx committed: %w", cerr))
		}
		if err := finishWikiCommit(stateDir, txPath, &tx); err != nil {
			return nil, fmt.Errorf("wiki committed, backup finalization pending (preserve metadata and run kn sync): %w", err)
		}
	}
	return targets, nil
}
