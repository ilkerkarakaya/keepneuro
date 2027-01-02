package consistency

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

type EvidenceRef struct {
	Path      string `json:"path"`
	LineStart int    `json:"line_start"`
	LineEnd   int    `json:"line_end"`
	Value     string `json:"value,omitempty"`
}
type Finding struct {
	Rule      string      `json:"rule"`
	Severity  string      `json:"severity"`
	Key       string      `json:"key"`
	Scope     string      `json:"scope,omitempty"`
	Message   string      `json:"message"`
	EvidenceA EvidenceRef `json:"evidence_a"`
	EvidenceB EvidenceRef `json:"evidence_b"`
}

// StagedOverlay supplies in-memory Git stage-0 contents and deletions so all
// consistency rules (including anchor_drift, symbol_ref, and lifecycle) evaluate
// the exact staged commit snapshot rather than unstaged working-tree edits/files.
type StagedOverlay struct {
	Blobs            map[string][]byte
	Deletes          map[string]bool
	DeletedRecordIDs map[string]bool
	// UntrackedLocalBrain records untracked `--local` brain/ docs retained in tmpStore as
	// rule sources while strictly preventing them from satisfying staged target references.
	UntrackedLocalBrain map[string]bool
	// TrackedStage0 records every regular non-ignored tracked path present in Git stage-0
	// so isExcludedInput never drops a stage-0 file that was deleted or altered in the working tree.
	TrackedStage0 map[string]bool
	// IgnoreMatcher optionally overrides working-tree ignore evaluation with a stage-0 matcher.
	IgnoreMatcher *workspace.IgnoreMatcher
	// FallbackReader optionally reads an unmodified tracked path from Git stage-0 (:0:./<rel>).
	// Returns (bytes, true, nil) when present in stage-0, (nil, false, nil) when untracked.
	FallbackReader func(rel string) ([]byte, bool, error)
}

type CheckOpts struct {
	ChangedPaths  []string
	Strict        bool
	StagedOverlay *StagedOverlay
}
type CheckReport struct {
	SchemaVersion     int       `json:"schema_version"`
	CheckedFiles      int       `json:"checked_files"`
	Findings          []Finding `json:"findings"`
	StrictExitNonZero bool      `json:"strict_exit_non_zero"`
}

var (
	checkRegexOnce sync.Once
	inlineCodeRe   *regexp.Regexp
	qualSymRe      *regexp.Regexp
	anchorRe       *regexp.Regexp
	fenceRe        *regexp.Regexp
	knRuleStartRe  *regexp.Regexp
	codeExts       = map[string]bool{".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".py": true, ".ps1": true, ".psm1": true, ".rs": true, ".java": true, ".kt": true, ".kts": true, ".cs": true, ".c": true, ".cc": true, ".cpp": true, ".cxx": true, ".h": true, ".hpp": true, ".sql": true, ".sh": true, ".bash": true, ".zsh": true, ".tf": true}
	stemModExts    = map[string]bool{".py": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".rs": true, ".java": true, ".kt": true, ".cs": true}
	pathExts       = map[string]bool{".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".py": true, ".ps1": true, ".psm1": true, ".rs": true, ".java": true, ".kt": true, ".kts": true, ".cs": true, ".c": true, ".cc": true, ".cpp": true, ".cxx": true, ".h": true, ".hpp": true, ".sql": true, ".sh": true, ".bash": true, ".zsh": true, ".tf": true, ".yaml": true, ".yml": true, ".json": true, ".toml": true, ".md": true}
	ignoreSymExts  = map[string]bool{"yaml": true, "yml": true, "json": true, "toml": true, "md": true, "txt": true, "sqlite": true, "sqlite3": true, "db": true, "env": true, "lock": true, "log": true, "exe": true, "pdf": true, "docx": true, "html": true, "css": true, "sql": true, "sh": true, "ps1": true, "go": true, "py": true, "ts": true, "js": true, "sum": true, "mod": true}
	stdlibPkgs     = map[string]bool{"sync": true, "os": true, "io": true, "fmt": true, "http": true, "json": true, "sql": true, "time": true, "path": true, "filepath": true, "strings": true, "bytes": true, "errors": true, "context": true, "math": true, "regexp": true, "sort": true, "bufio": true, "net": true, "url": true, "xml": true, "zip": true, "runtime": true, "syscall": true, "testing": true, "flag": true, "log": true, "reflect": true, "unicode": true}
	knownRoots     = []string{"internal/", "cmd/", "pkg/", "src/", "lib/", "app/", "scripts/", ".brain/", "brain/"}
	scopeAliases   = map[string]string{"production": "prod", "development": "dev", "testing": "test", "stage": "staging", "macos": "darwin"}
	ambientEnvVar  = map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "USERNAME": true, "USERPROFILE": true, "HOMEPATH": true, "HOMEDRIVE": true,
		"APPDATA": true, "LOCALAPPDATA": true, "PROGRAMFILES": true, "TEMP": true, "TMP": true, "TMPDIR": true, "PWD": true,
		"SHELL": true, "TERM": true, "CI": true, "GOOS": true, "GOARCH": true, "NODE_ENV": true, "TZ": true, "LANG": true,
		"LC_ALL": true, "XDG_CONFIG_HOME": true, "XDG_CACHE_HOME": true, "XDG_DATA_HOME": true, "XDG_STATE_HOME": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true, "COMSPEC": true, "SYSTEMROOT": true,
		"WINDIR": true, "OS": true, "LOGNAME": true, "HOSTNAME": true, "EDITOR": true, "VISUAL": true, "NO_COLOR": true,
		"FORCE_COLOR": true, "COLORTERM": true, "GOPATH": true, "GOROOT": true, "GOCACHE": true, "GOMODCACHE": true,
		"CGO_ENABLED": true, "GITHUB_ACTIONS": true, "DEBUG": true,
	}
)

func initCheckRegexes() {
	checkRegexOnce.Do(func() {
		inlineCodeRe = regexp.MustCompile("`([^`\r\n]+)`")
		qualSymRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_/-]*)\.([A-Za-z_][A-Za-z0-9_]*)$`)
		anchorRe = regexp.MustCompile(`\^?\[verified:([^:\s\]` + "`" + `]+):L(\d+)(?:-L?(\d+))?(?:=([^\]]+))?\]`)
		fenceRe = regexp.MustCompile(`^\s{0,3}(` + "`" + `{3,}|~{3,})(.*)$`)
		knRuleStartRe = regexp.MustCompile(`<!--\s*kn-rule:start\s+(\{.*\})\s*-->`)
	})
}

// Check executes all deterministic 0-token consistency rules over the indexed store.
func Check(ctx context.Context, store *index.Store, opts CheckOpts) (CheckReport, error) {
	initCheckRegexes()
	if store == nil || store.DB() == nil {
		return CheckReport{}, errors.New("consistency check requires an open index store")
	}
	root, err := os.OpenRoot(store.CanonicalRoot())
	if err != nil {
		return CheckReport{}, err
	}
	defer root.Close()
	var matcher *workspace.IgnoreMatcher
	if opts.StagedOverlay != nil && opts.StagedOverlay.IgnoreMatcher != nil {
		matcher = opts.StagedOverlay.IgnoreMatcher
	} else {
		var merr error
		matcher, merr = workspace.NewIgnoreMatcherForRoot(root, store.CanonicalRoot(), nil)
		if merr != nil {
			return CheckReport{}, fmt.Errorf("load ignore matcher for check: %w", merr)
		}
	}
	var checked int
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM files`).Scan(&checked); err != nil {
		return CheckReport{}, err
	}
	var all []Finding
	ci := workspace.IsPathCaseInsensitive(store.CanonicalRoot())
	ov := normalizeStagedOverlay(opts.StagedOverlay, ci)
	pol := &checkPolicy{
		root: root, canonRoot: store.CanonicalRoot(), ov: ov, matcher: matcher,
		cache: map[string]bool{}, shaCache: map[string]bool{}, liveCache: map[string]liveExtractEntry{},
		caseInsensitive: ci,
	}
	if len(opts.ChangedPaths) > 0 {
		pol.changedSet = make(map[string]bool, len(opts.ChangedPaths))
		for _, p := range opts.ChangedPaths {
			if n := cleanSlash(p); n != "" {
				pol.changedSet[pol.ovKey(n)] = true
			}
		}
	}
	for _, fn := range []func(context.Context, *sql.DB, *checkPolicy) ([]Finding, error){
		checkNumericUnit, checkSymbolRef, checkConfigEnv, checkAnchorDrift, checkLifecycle, checkNoteEvidence,
	} {
		fs, err := fn(ctx, store.DB(), pol)
		if err != nil {
			return CheckReport{}, err
		}
		all = append(all, fs...)
	}
	filtered := all[:0]
	for _, f := range all {
		if pol.isExcludedEvidence(f.EvidenceA.Path) || pol.isExcludedEvidence(f.EvidenceB.Path) {
			continue
		}
		filtered = append(filtered, f)
	}
	all = filtered
	if len(pol.changedSet) > 0 {
		ch := pol.changedSet
		kept := all[:0]
		for _, f := range all {
			match := ch[pol.ovKey(cleanSlash(f.EvidenceA.Path))] || ch[pol.ovKey(cleanSlash(f.EvidenceB.Path))]
			if !match && ov != nil && f.Rule == "lifecycle" && strings.HasPrefix(f.EvidenceB.Value, "missing id: ") {
				missingID := strings.TrimSpace(strings.TrimPrefix(f.EvidenceB.Value, "missing id: "))
				if ov.DeletedRecordIDs[missingID] {
					match = true
				}
			}
			if match {
				kept = append(kept, f)
			}
		}
		all = kept
	}
	for i := range all {
		all[i].Key = sanitizeCheckSnippet(all[i].Key)
		all[i].Scope = sanitizeCheckSnippet(all[i].Scope)
		all[i].Message = sanitizeCheckSnippet(all[i].Message)
		all[i].EvidenceA.Path = sanitizeCheckPath(all[i].EvidenceA.Path)
		all[i].EvidenceA.Value = sanitizeCheckSnippet(all[i].EvidenceA.Value)
		all[i].EvidenceB.Path = sanitizeCheckPath(all[i].EvidenceB.Path)
		all[i].EvidenceB.Value = sanitizeCheckSnippet(all[i].EvidenceB.Value)
	}
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i], all[j]
		return a.Rule < b.Rule || (a.Rule == b.Rule && (a.Key < b.Key || (a.Key == b.Key && (a.EvidenceA.Path < b.EvidenceA.Path || (a.EvidenceA.Path == b.EvidenceA.Path && a.EvidenceA.LineStart < b.EvidenceA.LineStart)))))
	})
	hasError := false
	for _, f := range all {
		if strings.EqualFold(f.Severity, "error") {
			hasError = true
			break
		}
	}
	return CheckReport{schema.SchemaVersion, checked, all, opts.Strict && hasError}, nil
}

func monorepoServiceRoot(relPath string) string {
	parts := strings.Split(cleanSlash(relPath), "/")
	if len(parts) < 3 {
		return ""
	}
	switch strings.ToLower(parts[0]) {
	case "services", "apps", "packages", "cmd", "modules", "crates", "libs", "charts":
		return strings.ToLower(parts[0] + "/" + parts[1])
	}
	return ""
}

type liveExtractEntry struct {
	fe extract.FileExtract
	ok bool
}

type checkPolicy struct {
	root            *os.Root
	canonRoot       string
	ov              *StagedOverlay
	matcher         *workspace.IgnoreMatcher
	cache           map[string]bool
	shaCache        map[string]bool
	liveCache       map[string]liveExtractEntry
	changedSet      map[string]bool
	caseInsensitive bool
}

func (cp *checkPolicy) liveExtract(rel string) (extract.FileExtract, bool) {
	norm := cleanSlash(rel)
	if cached, ok := cp.liveCache[norm]; ok {
		return cached.fe, cached.ok
	}
	exactRel, raw, err := workspace.ReadNonIgnoredRegularFile(cp.root, cp.canonRoot, norm, extract.MaxTextFileBytes, cp.matcher)
	if err != nil {
		cp.liveCache[norm] = liveExtractEntry{}
		return extract.FileExtract{}, false
	}
	fe, extErr := extract.ExtractBytes(exactRel, raw)
	if extErr != nil && len(fe.Symbols) == 0 && len(fe.Claims) == 0 {
		cp.liveCache[norm] = liveExtractEntry{}
		return extract.FileExtract{}, false
	}
	cp.liveCache[norm] = liveExtractEntry{fe: fe, ok: true}
	return fe, true
}

func (cp *checkPolicy) isFileSHAValid(rel, expectedSHA string) bool {
	if cp.ov != nil || strings.TrimSpace(expectedSHA) == "" {
		return true
	}
	norm := cleanSlash(rel)
	key := norm + "\x00" + expectedSHA
	if cached, ok := cp.shaCache[key]; ok {
		return cached
	}
	ok := workspace.VerifyEvidenceFileWithMatcher(cp.root, cp.canonRoot, norm, expectedSHA, extract.MaxTextFileBytes, cp.matcher) == workspace.EvidenceMatch
	cp.shaCache[key] = ok
	return ok
}

func (cp *checkPolicy) affectsChanged(paths ...string) bool {
	if len(cp.changedSet) == 0 {
		return true
	}
	for _, p := range paths {
		if n := cleanSlash(p); n != "" && cp.changedSet[cp.ovKey(n)] {
			return true
		}
	}
	return false
}

func (cp *checkPolicy) ovKey(clean string) string {
	if cp.caseInsensitive {
		return strings.ToLower(clean)
	}
	return clean
}

// isExcludedInput reports whether an indexed file path must be excluded BEFORE rule grouping
// (active ignore, symlink parent/leaf, non-regular file, or non-ENOENT error).
func (cp *checkPolicy) isExcludedInput(rel string) bool {
	return cp.isExcluded(rel, false)
}

// isExcludedEvidence filters finding evidence references (allowing legitimate ENOENT for missing-file rules).
func (cp *checkPolicy) isExcludedEvidence(rel string) bool {
	if strings.TrimSpace(rel) == "" {
		return false
	}
	return cp.isExcluded(rel, true)
}

func (cp *checkPolicy) isExcluded(rel string, allowMissing bool) bool {
	norm := cleanSlash(rel)
	if norm == "" {
		return true
	}
	key := fmt.Sprintf("%v\x00%s", allowMissing, norm)
	if cached, ok := cp.cache[key]; ok {
		return cached
	}
	excluded := false
	if cp.matcher != nil {
		if err := cp.matcher.EnsurePath(norm); err != nil || cp.matcher.Match(norm, false) {
			excluded = true
		}
	}
	if !excluded && cp.ov != nil {
		ovK := cp.ovKey(norm)
		if _, ok := cp.ov.Blobs[ovK]; ok {
			cp.cache[key] = false
			return false
		}
		if cp.ov.TrackedStage0[ovK] {
			cp.cache[key] = false
			return false
		}
		if cp.ov.Deletes[ovK] {
			cp.cache[key] = false
			return false
		}
	}
	if !excluded {
		exactRel, f, _, rerr := workspace.OpenNonIgnoredRegularFile(cp.root, cp.canonRoot, norm, 0, cp.matcher)
		if rerr != nil {
			if allowMissing && errors.Is(rerr, os.ErrNotExist) {
				excluded = false
			} else {
				excluded = true
			}
		} else {
			_ = f.Close()
			if exactRel != norm && cp.matcher != nil {
				if err := cp.matcher.EnsurePath(exactRel); err != nil || cp.matcher.Match(exactRel, false) {
					excluded = true
				}
			}
		}
	}
	cp.cache[key] = excluded
	return excluded
}

func isIgnorableUnitlessClaim(ent, rawAttr, na, srcKind string) bool {
	// Array-indexed entries (e.g. kaynaklar[1].yil, items[0].id) refer to distinct positional
	// records across files, never the same cross-document specification constant.
	if strings.ContainsRune(ent, '[') || strings.ContainsRune(ent, ']') {
		return true
	}
	// Tiny 1-2 character identifiers (e.g. sz, S, w, h, x, y, i, n) are almost always local
	// loop/geometry variables rather than project-wide constants.
	if len(na) <= 2 {
		return true
	}
	// Document-local bibliographic/frontmatter metadata ordinals vary intentionally per file.
	switch na {
	case "id", "no", "konuno", "surum", "version", "schemaversion",
		"yil", "year", "date", "page", "sayfa", "index", "order", "sira",
		"count", "total", "toplam", "toplamkaynak", "line", "step":
		return true
	}
	lowRaw := strings.NewReplacer("İ", "i", "I", "i", "ı", "i", "Ş", "s", "ş", "s", "Ğ", "g", "ğ", "g", "Ü", "u", "ü", "u", "Ö", "o", "ö", "o", "Ç", "c", "ç", "c").Replace(strings.TrimSpace(rawAttr))
	lowRaw = strings.ToLower(lowRaw)
	for _, suf := range []string{"_no", "-no", "_id", "-id", "_count", "-count", "_year", "-year", "_yil", "-yil", "_index", "-index", "_page", "-page", "_sayfa", "-sayfa"} {
		if strings.HasSuffix(lowRaw, suf) {
			return true
		}
	}
	return false
}

type productID struct{ product, model string }

type numericTableRow struct {
	path  string
	line  int
	id    productID
	cells []string
}

type numericClaim struct {
	path, svc, ent, attr, scope, raw, srcKind string
	ls, le                                    int
	nv                                        float64
	row                                       *numericTableRow
	cell                                      int
}

func (c *numericClaim) product() productID {
	if c.row == nil {
		return productID{}
	}
	return c.row.id
}

// A known scope or product can identify a repeated specification. Other
// cells distinguish scenarios for that product, but cannot identify it.
type tableScenario struct {
	path  string
	id    productID
	cells string
}

func (c *numericClaim) scenario() (tableScenario, bool) {
	if c.row == nil || (c.scope == "" && c.row.id == (productID{})) {
		return tableScenario{}, false
	}
	// Exclude the quantity being compared. Column order carries no meaning.
	others := slices.Clone(c.row.cells)
	if c.cell < len(others) {
		others = slices.Delete(others, c.cell, c.cell+1)
	}
	slices.Sort(others)
	return tableScenario{c.path, c.row.id, strings.Join(others, "\x00")}, true
}

// unscoped reports whether the document itself names no environment. A folder
// such as parts_production is about manufacturing, not a production environment.
func (c *numericClaim) unscoped() bool {
	return c.scope == "" || c.scope == normScope(extract.PathScope(c.path))
}

// siblingFolders reports whether two files live in folders where neither contains the other.
func siblingFolders(a, b string) bool {
	da, db := path.Dir(a)+"/", path.Dir(b)+"/"
	return da != "./" && db != "./" && !strings.HasPrefix(da, db) && !strings.HasPrefix(db, da)
}

// Keep a second distinct value from the first table. Another file can agree
// with the first row and still contradict a later one.
type numericBaseline struct {
	first, alternate *numericClaim
}

func (b numericBaseline) against(cur *numericClaim) *numericClaim {
	if b.alternate != nil && cur.path != b.first.path && ValuesEqual(b.first.nv, cur.nv) {
		return b.alternate
	}
	return b.first
}

func checkNumericUnit(ctx context.Context, db *sql.DB, pol *checkPolicy) ([]Finding, error) {
	type gKey struct{ key, scope, unit string }
	var lastRow *numericTableRow
	groups, order := map[gKey][]numericClaim{}, []gKey{}
	err := queryEach(ctx, db, `SELECT c.file_path, c.entity, c.attribute, c.scope, c.value_raw, c.unit_raw, c.line_start, c.line_end, c.source_kind, f.scope, f.sha256
		FROM claims c JOIN files f ON f.path = c.file_path WHERE c.source_kind IN ('structured','table','code') AND LOWER(f.record_status) NOT IN ('superseded','deprecated') ORDER BY c.file_path, c.line_start, c.id`, func(r *sql.Rows) error {
		var p, ent, attr, cSc, vRaw, uRaw, srcKind, fSc, fSHA string
		var ls, le int
		if err := r.Scan(&p, &ent, &attr, &cSc, &vRaw, &uRaw, &ls, &le, &srcKind, &fSc, &fSHA); err != nil {
			return err
		}
		if pol.isExcludedInput(p) || !pol.isFileSHAValid(p, fSHA) {
			return nil
		}
		ne, na := normIdent(ent), normIdent(attr)
		if ne == "" || na == "" {
			return nil
		}
		nv, bu, numeric := NormalizeValue(vRaw, uRaw)
		var row *numericTableRow
		cell := math.MaxInt // A numeric model identifies the row and has no cell.
		if srcKind == "table" && ls == le && ls > 0 {
			// Claims arrive in file and line order. Share the completed row
			// even when the product column follows the quantity.
			if lastRow == nil || lastRow.path != p || lastRow.line != ls {
				lastRow = &numericTableRow{path: p, line: ls}
			}
			row = lastRow
			switch na {
			case "model":
				row.id.model = normIdent(vRaw + uRaw)
			case "product", "urun":
				row.id.product = normIdent(vRaw + uRaw)
			default:
				cell = len(row.cells)
				if numeric {
					row.cells = append(row.cells, fmt.Sprintf("%q%g%q", na, nv, bu))
				} else {
					row.cells = append(row.cells, fmt.Sprintf("%q%q%q", na, vRaw, uRaw))
				}
			}
		}
		if numeric {
			if bu == "" && isIgnorableUnitlessClaim(ent, attr, na, srcKind) {
				return nil
			}
			sc := normScope(cSc)
			if sc == "" {
				sc = normScope(fSc)
			}
			ls = max(1, ls)
			le = max(ls, le)
			gk := gKey{ne + "." + na, sc, bu}
			if _, ex := groups[gk]; !ex {
				order = append(order, gk)
			}
			groups[gk] = append(groups[gk], numericClaim{
				path: p, svc: monorepoServiceRoot(p), ent: ent, attr: attr, scope: sc,
				raw: strings.TrimSpace(vRaw + " " + uRaw), srcKind: srcKind, ls: ls, le: le, nv: nv,
				row: row, cell: cell,
			})
		}
		return nil
	})
	var out []Finding
	compare := func(base, cur *numericClaim, severity string) {
		if base == nil || ValuesEqual(base.nv, cur.nv) || (base.path == cur.path && base.ls == cur.ls) {
			return
		}
		// Sibling folders often describe different variants that reuse part names.
		if base.unscoped() && cur.unscoped() && base.srcKind == "table" && cur.srcKind == "table" && siblingFolders(base.path, cur.path) {
			severity = "warning"
		}
		out = append(out, Finding{"numeric_unit", severity, base.ent + "." + base.attr, base.scope,
			fmt.Sprintf("conflicting %s.%s (%s vs %s)", base.ent, base.attr, base.raw, cur.raw),
			EvidenceRef{base.path, base.ls, base.le, base.raw}, EvidenceRef{cur.path, cur.ls, cur.le, cur.raw}})
	}
	for _, gk := range order {
		items := groups[gk]
		if len(items) < 2 {
			continue
		}
		// Split only fully qualified groups. If another source lacks the model
		// column, preserve cross-document checks against that unqualified value.
		qualified := true
		firstID := items[0].product()
		for i := range items {
			id := items[i].product()
			if id == (productID{}) ||
				(id.product == "") != (firstID.product == "") || (id.model == "") != (firstID.model == "") {
				qualified = false
				break
			}
		}
		// Compare every claim within its monorepo service root AND against any root/shared ("") claim
		// so --changed on any conflicting service file always surfaces the shared contradiction.
		type serviceProduct struct {
			service string
			product productID
		}
		baseBySvc := map[serviceProduct]numericBaseline{}
		type folderKey struct {
			serviceProduct
			dir string
		}
		byFolder := map[folderKey]numericBaseline{}
		addTo := func(b numericBaseline, cur *numericClaim) numericBaseline {
			if b.first == nil {
				b.first = cur
			} else if b.alternate == nil && b.first.path == cur.path && b.first.srcKind == "table" &&
				cur.srcKind == "table" && !ValuesEqual(b.first.nv, cur.nv) {
				b.alternate = cur
			}
			return b
		}
		// The first table can come from an unrelated folder. Then look for a
		// conflict in the folder of this table and in its parent folders.
		related := func(key serviceProduct, base, cur *numericClaim) *numericClaim {
			if !cur.unscoped() || base == nil || base.srcKind != "table" || cur.srcKind != "table" || !siblingFolders(base.path, cur.path) {
				return base
			}
			for dir := path.Dir(cur.path); ; dir = path.Dir(dir) {
				if b := byFolder[folderKey{key, dir}]; b.first != nil {
					if near := b.against(cur); near.path != cur.path && !ValuesEqual(near.nv, cur.nv) {
						return near
					}
				}
				if dir == "." || dir == "/" {
					return base
				}
			}
		}
		group := func(item *numericClaim) serviceProduct {
			key := serviceProduct{service: item.svc}
			if qualified {
				key.product = item.product()
			}
			return key
		}
		for i := range items {
			cur := &items[i]
			key := group(cur)
			baseBySvc[key] = addTo(baseBySvc[key], cur)
			if cur.srcKind == "table" {
				fk := folderKey{key, path.Dir(cur.path)}
				byFolder[fk] = addTo(byFolder[fk], cur)
			}
		}

		scenarios := map[tableScenario]*numericClaim{}
		for i := range items {
			cur := &items[i]
			key := group(cur)
			base := related(key, baseBySvc[key].against(cur), cur)
			switch {
			case base.path == cur.path && base.srcKind == "table" && cur.srcKind == "table":
				if s, ok := cur.scenario(); ok {
					if prev := scenarios[s]; prev != nil {
						compare(prev, cur, "error")
						break
					}
					scenarios[s] = cur
				}
				compare(base, cur, "warning")
			case base.path == cur.path && base.srcKind == "code" && cur.srcKind == "code":
				// Different functions can reuse local variable names.
			default:
				compare(base, cur, "error")
			}
			if cur.svc != "" {
				sharedKey := serviceProduct{product: key.product}
				compare(related(sharedKey, baseBySvc[sharedKey].against(cur), cur), cur, "error")
			}
		}
	}
	return out, err
}

func checkSymbolRef(ctx context.Context, db *sql.DB, pol *checkPolicy) ([]Finding, error) {
	ov := pol.ov
	filesSet, baseSet, pkgFiles, symAny, symQual := map[string]bool{}, map[string]bool{}, map[string]string{}, map[string]bool{}, map[string]bool{}
	pkgKeys := func(n string) []string {
		ext := strings.ToLower(path.Ext(n))
		dir := path.Dir(n)
		var keys []string
		if dir != "" && dir != "." {
			if base := path.Base(dir); !stdlibPkgs[base] {
				keys = append(keys, base)
			}
			keys = append(keys, dir)
		}
		if stemModExts[ext] {
			if stem := strings.TrimSuffix(path.Base(n), ext); stem != "" && !stdlibPkgs[stem] {
				keys = append(keys, stem)
			}
		}
		return keys
	}
	staleSymFiles := map[string]bool{}
	err1 := queryEach(ctx, db, `SELECT path, sha256 FROM files ORDER BY path`, func(r *sql.Rows) error {
		var p, fSHA string
		if err := r.Scan(&p, &fSHA); err != nil {
			return err
		}
		if pol.isExcludedInput(p) {
			return nil
		}
		n := cleanSlash(p)
		if pol.ov != nil && pol.ov.UntrackedLocalBrain[pol.ovKey(n)] {
			return nil
		}
		filesSet[pol.ovKey(n)], baseSet[pol.ovKey(path.Base(n))] = true, true
		if codeExts[strings.ToLower(path.Ext(n))] {
			for _, pk := range pkgKeys(n) {
				if pkgFiles[pk] == "" {
					pkgFiles[pk] = n
				}
			}
			if !pol.isFileSHAValid(n, fSHA) {
				staleSymFiles[n] = true
			}
		}
		return nil
	})
	err2 := queryEach(ctx, db, `SELECT s.file_path, s.name, f.sha256 FROM symbols s JOIN files f ON f.path = s.file_path WHERE s.kind NOT IN ('import','env')`, func(r *sql.Rows) error {
		var fp, name, fSHA string
		if err := r.Scan(&fp, &name, &fSHA); err != nil {
			return err
		}
		if pol.isExcludedInput(fp) {
			return nil
		}
		cleanFP := cleanSlash(fp)
		if pol.ov != nil && pol.ov.UntrackedLocalBrain[pol.ovKey(cleanFP)] {
			return nil
		}
		if !pol.isFileSHAValid(cleanFP, fSHA) {
			staleSymFiles[cleanFP] = true
			return nil
		}
		symAny[name] = true
		for _, pk := range pkgKeys(cleanFP) {
			symQual[pk+"."+name] = true
		}
		return nil
	})
	for fp := range staleSymFiles {
		if fe, ok := pol.liveExtract(fp); ok {
			for _, sym := range fe.Symbols {
				if sym.Kind == "import" || sym.Kind == "env" {
					continue
				}
				symAny[sym.Name] = true
				for _, pk := range pkgKeys(fp) {
					symQual[pk+"."+sym.Name] = true
				}
			}
		}
	}
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	var out []Finding
	err := scanDocs(ctx, db, pol, `SELECT path FROM files WHERE (LOWER(path) LIKE '.brain/memory/%' OR LOWER(path) LIKE '.brain/wiki/%' OR LOWER(path) LIKE 'brain/memory/%' OR LOWER(path) LIKE 'brain/wiki/%') AND LOWER(path) LIKE '%.md' AND LOWER(record_status) NOT IN ('superseded','deprecated') ORDER BY path`, func(doc string, lines []string) {
		seen := map[string]bool{}
		emit := func(ref string, ln int, msg string, evB EvidenceRef) {
			seen[ref] = true
			out = append(out, Finding{"symbol_ref", "error", ref, "", msg, EvidenceRef{doc, ln, ln, ref}, evB})
		}
		checkRef := func(raw string, ln int, isFix bool) {
			ref := strings.TrimSpace(raw)
			if ref == "" || seen[ref] || strings.HasPrefix(ref, "verified:") || strings.Contains(ref, "://") || strings.ContainsAny(ref, " \t*<>{}") {
				return
			}
			base := stripLocSuffix(ref)
			if (strings.Contains(base, "/") && looksLikeProjectPath(base)) || (isFix && looksLikeProjectPath(base)) {
				cp := cleanSlash(base)
				cpKey := pol.ovKey(cp)
				ok := (strings.Contains(cp, "/") && filesSet[cpKey]) || (!strings.Contains(cp, "/") && baseSet[cpKey])
				fallbackAllowed := true
				if !ok && ov != nil {
					if _, hasBlob := ov.Blobs[cpKey]; hasBlob {
						ok = true
					} else if ov.Deletes[cpKey] {
						ok = false
						fallbackAllowed = false
					} else if ov.FallbackReader != nil {
						if _, inIdx, ferr := ov.FallbackReader(cp); ferr == nil && inIdx {
							ok = true
						} else if ferr != nil || inIdx {
							ok = false
							fallbackAllowed = false
						}
					}
				}
				if !ok && fallbackAllowed {
					if _, f, _, oerr := workspace.OpenNonIgnoredRegularFile(pol.root, pol.canonRoot, cp, 0, pol.matcher); oerr == nil {
						_ = f.Close()
						ok = true
					}
				}
				if !ok {
					emit(ref, ln, "missing referenced file: "+cp, EvidenceRef{cp, 1, 1, "missing file"})
				}
				return
			}
			if m := qualSymRe.FindStringSubmatch(base); m != nil && !ignoreSymExts[strings.ToLower(m[2])] {
				if pf := pkgFiles[m[1]]; pf != "" && !symQual[m[1]+"."+m[2]] {
					emit(ref, ln, "missing symbol in package: "+base, EvidenceRef{pf, 1, 1, "symbol not found"})
				} else if isFix && pf == "" && !symAny[m[2]] {
					emit(ref, ln, "missing fix_ref symbol: "+base, EvidenceRef{doc, ln, ln, "symbol not found"})
				}
			} else if isFix && !symAny[base] && !ignoreSymExts[strings.TrimPrefix(strings.ToLower(path.Ext(base)), ".")] {
				emit(ref, ln, "missing fix_ref target: "+base, EvidenceRef{doc, ln, ln, "symbol not found"})
			}
		}
		fm, bodyStart := parseFrontmatterMeta(lines)
		for _, fr := range fm.fixRefs {
			checkRef(fr.val, fr.line, true)
		}
		scanNonFenced(lines, bodyStart, func(ln int, line string) {
			for _, m := range inlineCodeRe.FindAllStringSubmatch(line, -1) {
				checkRef(m[1], ln, false)
			}
		})
	})
	return out, err
}

func checkConfigEnv(ctx context.Context, db *sql.DB, pol *checkPolicy) ([]Finding, error) {
	type envLoc struct {
		key, path string
		line      int
	}
	defined, used, usedOrder, primaryEnv := map[string]envLoc{}, map[string]envLoc{}, []string{}, ""
	staleStructuredEnv := map[string]bool{}
	staleCodeEnv := map[string]bool{}
	if err := queryEach(ctx, db, `SELECT s.name, s.file_path, s.line, f.sha256 FROM symbols s JOIN files f ON f.path = s.file_path WHERE s.kind = 'env' AND f.derived = 0 AND f.kind = 'structured'
		UNION ALL SELECT c.attribute, c.file_path, c.line_start, f.sha256 FROM claims c JOIN files f ON f.path = c.file_path WHERE c.entity = 'env' AND c.source_kind = 'structured' AND f.derived = 0 ORDER BY 2, 3`, func(r *sql.Rows) error {
		var k, fp, fSHA string
		var ln int
		if err := r.Scan(&k, &fp, &ln, &fSHA); err != nil {
			return err
		}
		if pol.isExcludedInput(fp) {
			return nil
		}
		if !pol.isFileSHAValid(fp, fSHA) {
			staleStructuredEnv[cleanSlash(fp)] = true
			return nil
		}
		if b := path.Base(strings.ToLower(cleanSlash(fp))); b == ".env" || strings.HasPrefix(b, ".env.") || strings.HasSuffix(b, ".env") || !strings.HasSuffix(b, ".md") {
			if primaryEnv == "" {
				primaryEnv = fp
			}
			if _, ok := defined[k]; !ok {
				defined[k] = envLoc{k, fp, max(1, ln)}
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// Also detect ANY stale structured or code file in `files` even if it previously had zero env
	// symbols (e.g. a Go file that added its very first os.Getenv("...") without running kn sync).
	if err := queryEach(ctx, db, `SELECT path, kind, sha256 FROM files WHERE derived = 0 AND kind IN ('structured','code')`, func(r *sql.Rows) error {
		var fp, kind, fSHA string
		if err := r.Scan(&fp, &kind, &fSHA); err != nil {
			return err
		}
		if pol.isExcludedInput(fp) || pol.isFileSHAValid(fp, fSHA) {
			return nil
		}
		norm := cleanSlash(fp)
		if kind == "structured" {
			staleStructuredEnv[norm] = true
		} else if kind == "code" {
			staleCodeEnv[norm] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	staleStructuredPaths := make([]string, 0, len(staleStructuredEnv))
	for fp := range staleStructuredEnv {
		staleStructuredPaths = append(staleStructuredPaths, fp)
	}
	sort.Strings(staleStructuredPaths)
	for _, fp := range staleStructuredPaths {
		if fe, ok := pol.liveExtract(fp); ok {
			b := path.Base(strings.ToLower(fp))
			if b == ".env" || strings.HasPrefix(b, ".env.") || strings.HasSuffix(b, ".env") || !strings.HasSuffix(b, ".md") {
				for _, s := range fe.Symbols {
					if s.Kind == "env" {
						if primaryEnv == "" {
							primaryEnv = fp
						}
						if _, ok := defined[s.Name]; !ok {
							defined[s.Name] = envLoc{s.Name, fp, max(1, s.Line)}
						}
					}
				}
				for _, c := range fe.Claims {
					if c.Entity == "env" && c.SourceKind == "structured" {
						if primaryEnv == "" {
							primaryEnv = fp
						}
						if _, ok := defined[c.Attribute]; !ok {
							defined[c.Attribute] = envLoc{c.Attribute, fp, max(1, c.LineStart)}
						}
					}
				}
			}
		}
	}
	if primaryEnv == "" {
		return nil, nil
	}
	if err := queryEach(ctx, db, `SELECT s.name, s.file_path, s.line, f.sha256 FROM symbols s JOIN files f ON f.path = s.file_path WHERE s.kind = 'env' AND f.derived = 0 AND f.kind = 'code' ORDER BY s.file_path, s.line`, func(r *sql.Rows) error {
		var k, fp, fSHA string
		var ln int
		if err := r.Scan(&k, &fp, &ln, &fSHA); err != nil {
			return err
		}
		if pol.isExcludedInput(fp) {
			return nil
		}
		if !pol.isFileSHAValid(fp, fSHA) {
			staleCodeEnv[cleanSlash(fp)] = true
			return nil
		}
		if !isTestCodeFile(fp) {
			if _, ok := used[k]; !ok {
				used[k], usedOrder = envLoc{k, fp, max(1, ln)}, append(usedOrder, k)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	staleCodePaths := make([]string, 0, len(staleCodeEnv))
	for fp := range staleCodeEnv {
		staleCodePaths = append(staleCodePaths, fp)
	}
	sort.Strings(staleCodePaths)
	for _, fp := range staleCodePaths {
		if isTestCodeFile(fp) {
			continue
		}
		if fe, ok := pol.liveExtract(fp); ok {
			for _, s := range fe.Symbols {
				if s.Kind == "env" {
					if _, exists := used[s.Name]; !exists {
						used[s.Name], usedOrder = envLoc{s.Name, fp, max(1, s.Line)}, append(usedOrder, s.Name)
					}
				}
			}
		}
	}
	var unused []envLoc
	for k, loc := range defined {
		if _, ok := used[k]; !ok {
			unused = append(unused, loc)
		}
	}
	sort.Slice(unused, func(i, j int) bool { return unused[i].key < unused[j].key })
	var out []Finding
	for _, k := range usedOrder {
		if _, ok := defined[k]; ok || ambientEnvVar[strings.ToUpper(k)] {
			continue
		}
		cl, best, bestSc := used[k], envLoc{}, 0
		for _, c := range unused {
			if sc := envKeySimilarity(k, c.key); sc > bestSc {
				best, bestSc = c, sc
			}
		}
		if bestSc > 0 {
			out = append(out, Finding{"config_env", "error", k, "", fmt.Sprintf("env key %s missing from config (closest: %s)", k, best.key), EvidenceRef{best.path, best.line, best.line, best.key}, EvidenceRef{cl.path, cl.line, cl.line, k}})
		} else {
			out = append(out, Finding{"config_env", "warning", k, "", fmt.Sprintf("env key %s missing from %s", k, primaryEnv), EvidenceRef{primaryEnv, 1, 1, "missing " + k}, EvidenceRef{cl.path, cl.line, cl.line, k}})
		}
	}
	return out, nil
}

var asn1PEMBodyRe = regexp.MustCompile(`\b(?:MII[EFJ]|MIIC|MIG[A-Za-z0-9])[A-Za-z0-9+/]{20,}={0,2}\b`)

func sanitizeAnchorExpected(val string, targetHasPEM bool) string {
	if targetHasPEM || asn1PEMBodyRe.MatchString(val) || security.LooksLikeOpaquePEMBody(val) {
		return "[REDACTED]"
	}
	return sanitizeCheckSnippet(val)
}

func sanitizeAnchorFull(full, exp string) string {
	if exp != "" && sanitizeAnchorExpected(exp, false) == "[REDACTED]" {
		// Use strings.Index (never LastIndex) so trailing Base64 '=' / '==' padding
		// inside exp cannot preserve the secret body before the final '='.
		if eqIdx := strings.Index(full, "="); eqIdx >= 0 {
			full = full[:eqIdx+1] + "[REDACTED]]"
		} else {
			return "[REDACTED]"
		}
	}
	return sanitizeAnchorExpected(full, false)
}

func checkAnchorDrift(ctx context.Context, db *sql.DB, pol *checkPolicy) ([]Finding, error) {
	canonRoot := pol.canonRoot
	var out []Finding
	var anchorErr error
	err := scanDocs(ctx, db, pol, `SELECT path FROM files WHERE LOWER(path) LIKE '%.md' AND LOWER(record_status) NOT IN ('superseded','deprecated') ORDER BY path`, func(doc string, lines []string) {
		// Preserve raw doc/target in EvidenceA.Path and EvidenceB.Path until after Check()'s
		// --changed / --staged filter runs; Check() sanitizes all emitted finding paths afterward.
		safeDocLines := extract.SanitizeMarkdownTableLines(lines)
		srcPEM := pemLineFlags(lines)
		for idx := range safeDocLines {
			if idx < len(srcPEM) && srcPEM[idx] {
				safeDocLines[idx] = "[REDACTED]"
			}
		}
		scanNonFenced(safeDocLines, 0, func(ln int, line string) {
			codeSpans := inlineCodeRe.FindAllStringIndex(line, -1)
			prevEnd := 0
			for _, idx := range anchorRe.FindAllStringSubmatchIndex(line, -1) {
				if insideAnySpan(idx[0], codeSpans) {
					continue
				}
				rawTarget := line[idx[2]:idx[3]]
				target := cleanSlash(rawTarget)
				if pol.ov != nil {
					target = cleanStagedPath(rawTarget)
				}
				full := line[idx[0]:idx[1]]
				safeTarget := sanitizeCheckPath(target)
				ls, _ := strconv.Atoi(line[idx[4]:idx[5]])
				le := ls
				if idx[6] >= 0 {
					le, _ = strconv.Atoi(line[idx[6]:idx[7]])
				}
				exp := ""
				if idx[8] >= 0 {
					exp = strings.TrimSpace(line[idx[8]:idx[9]])
				}
				safeFull := sanitizeAnchorFull(full, exp)
				seg := line[prevEnd:idx[0]]
				prevEnd = idx[1]
				if ls <= 0 || le < ls {
					out = append(out, Finding{"anchor_drift", "error", safeTarget, "", fmt.Sprintf("invalid anchor range %s:L%d-L%d", safeTarget, ls, le), EvidenceRef{doc, ln, ln, safeFull}, EvidenceRef{target, 1, 1, fmt.Sprintf("invalid L%d-L%d", ls, le)}})
					continue
				}
				if pol.ov != nil {
					if !isSafeStagedRelPath(target) {
						out = append(out, Finding{"anchor_drift", "error", safeTarget, "", "unsafe anchor path: " + safeTarget, EvidenceRef{doc, ln, ln, safeFull}, EvidenceRef{target, ls, le, "invalid path"}})
						continue
					}
				} else if _, err := security.SafeJoin(canonRoot, target); err != nil {
					out = append(out, Finding{"anchor_drift", "error", safeTarget, "", "unsafe anchor path: " + safeTarget, EvidenceRef{doc, ln, ln, safeFull}, EvidenceRef{target, ls, le, "invalid path"}})
					continue
				}
				if !pol.affectsChanged(doc, target) {
					continue
				}
				if pol.isExcludedEvidence(target) {
					continue
				}
				tLines, err := readOverlayLinesPol(pol, target)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						out = append(out, Finding{"anchor_drift", "error", safeTarget, "", "anchor target missing: " + safeTarget, EvidenceRef{doc, ln, ln, safeFull}, EvidenceRef{target, ls, le, "missing file"}})
						continue
					}
					if errors.Is(err, workspace.ErrIgnoredPath) || errors.Is(err, workspace.ErrSymlinkPath) {
						continue
					}
					anchorErr = errors.Join(anchorErr, err)
					continue
				}
				if le > len(tLines) {
					eof := max(1, len(tLines))
					out = append(out, Finding{"anchor_drift", "error", safeTarget, "", fmt.Sprintf("anchor %s:L%d-L%d past EOF (%d)", safeTarget, ls, le, len(tLines)), EvidenceRef{doc, ln, ln, safeFull}, EvidenceRef{target, min(ls, eof), eof, fmt.Sprintf("EOF at L%d", len(tLines))}})
					continue
				}
				rawSliceText := strings.Join(tLines[ls-1:le], "\n")
				safeLines := tLines
				if isMarkdownRelPath(target) {
					safeLines = extract.SanitizeMarkdownTableLines(tLines)
				}
				safeLines = extract.SanitizeLinesForPath(target, safeLines)
				pemFlags := pemLineFlags(tLines)
				hasPEM := false
				sliceRedacted := false
				for li := ls - 1; li < le && li < len(tLines); li++ {
					if li < len(pemFlags) && pemFlags[li] {
						hasPEM = true
					}
					if li < len(safeLines) && safeLines[li] != tLines[li] {
						sliceRedacted = true
					}
				}
				safeSlice := sanitizeCheckSnippet(strings.Join(safeLines[ls-1:le], "\n"))
				if hasPEM {
					safeSlice = "[REDACTED]"
				}
				if exp != "" {
					if !strings.Contains(rawSliceText, exp) {
						safeExp := sanitizeAnchorExpected(exp, hasPEM || sliceRedacted)
						out = append(out, Finding{"anchor_drift", "error", safeTarget, "", fmt.Sprintf("anchored slice %s:L%d-L%d missing %q", safeTarget, ls, le, safeExp), EvidenceRef{doc, ln, ln, safeExp}, EvidenceRef{target, ls, le, safeSlice}})
					}
					continue
				}
				var toks []string
				for _, cm := range inlineCodeRe.FindAllStringSubmatch(seg, -1) {
					tok := strings.TrimSpace(cm[1])
					if tok != "" && !strings.HasPrefix(tok, "verified:") && cleanSlash(stripLocSuffix(tok)) != target {
						toks = append(toks, tok)
					}
				}
				if len(toks) > 0 {
					matched := false
					for _, tok := range toks {
						if strings.Contains(rawSliceText, tok) {
							matched = true
							break
						}
					}
					if !matched {
						safeTok := sanitizeAnchorExpected(toks[0], hasPEM || sliceRedacted)
						out = append(out, Finding{"anchor_drift", "error", safeTarget, "", fmt.Sprintf("anchored slice %s:L%d-L%d missing %q", safeTarget, ls, le, safeTok), EvidenceRef{doc, ln, ln, safeTok}, EvidenceRef{target, ls, le, safeSlice}})
					}
				}
			}
		})
	})
	return out, errors.Join(err, anchorErr)
}

func checkLifecycle(ctx context.Context, db *sql.DB, pol *checkPolicy) ([]Finding, error) {
	type memRec struct {
		path, id, status, sup, scope string
		idLine, supLine              int
		untracked                    bool
	}
	var recs []memRec
	byID := map[string][]memRec{}
	trackedByID := map[string][]memRec{}
	addRec := func(rec memRec) {
		recs = append(recs, rec)
		if rec.id != "" {
			byID[rec.id] = append(byID[rec.id], rec)
			if !rec.untracked {
				trackedByID[rec.id] = append(trackedByID[rec.id], rec)
			}
		}
	}
	if err := scanDocs(ctx, db, pol, `SELECT path FROM files WHERE (LOWER(path) LIKE '.brain/memory/%' OR LOWER(path) LIKE 'brain/memory/%') AND LOWER(path) LIKE '%.md' ORDER BY path`, func(p string, lines []string) {
		isUntracked := pol.ov != nil && pol.ov.UntrackedLocalBrain[pol.ovKey(cleanSlash(p))]
		fm, bodyStart := parseFrontmatterMeta(lines)
		if fm.id != "" || fm.sup != "" {
			addRec(memRec{p, fm.id, strings.ToLower(fm.status), fm.sup, normScope(fm.scope), max(1, fm.idLine), max(1, fm.supLine), isUntracked})
		}
		for i := bodyStart; i < len(lines); i++ {
			if m := knRuleStartRe.FindStringSubmatch(lines[i]); m != nil {
				var blk struct {
					ID           string `json:"id"`
					Status       string `json:"status"`
					SupersededBy string `json:"superseded_by"`
					Scope        string `json:"scope"`
				}
				if json.Unmarshal([]byte(m[1]), &blk) == nil && (blk.ID != "" || blk.SupersededBy != "") {
					addRec(memRec{p, strings.TrimSpace(blk.ID), strings.ToLower(strings.TrimSpace(blk.Status)), strings.TrimSpace(blk.SupersededBy), normScope(blk.Scope), i + 1, i + 1, isUntracked})
				}
			}
		}
	}); err != nil {
		return nil, err
	}
	var out []Finding
	type dupKey struct{ id, scope string }
	active := map[dupKey]memRec{}
	for _, r := range recs {
		if r.id != "" && !extract.IsInactiveStatus(r.status) {
			if prev, ex := active[dupKey{r.id, r.scope}]; ex && (prev.path != r.path || prev.idLine != r.idLine) {
				out = append(out, Finding{"lifecycle", "error", r.id, r.scope, fmt.Sprintf("duplicate active id %q in scope %q", r.id, r.scope), EvidenceRef{prev.path, prev.idLine, prev.idLine, r.id}, EvidenceRef{r.path, r.idLine, r.idLine, r.id}})
			} else if !ex {
				active[dupKey{r.id, r.scope}] = r
			}
		}
		if r.sup == "" {
			continue
		}
		key := r.id
		if key == "" {
			key = r.sup
		}
		// Tracked/staged records MUST resolve superseded_by strictly within committed/staged records
		// so an untracked local brain/ record can never mask a dangling reference in a commit.
		lookupMap := byID
		if pol.ov != nil && !r.untracked {
			lookupMap = trackedByID
		}
		targets := lookupMap[r.sup]
		if len(targets) == 0 {
			out = append(out, Finding{"lifecycle", "error", key, r.scope, fmt.Sprintf("dangling superseded_by %q", r.sup), EvidenceRef{r.path, r.supLine, r.supLine, "superseded_by: " + r.sup}, EvidenceRef{r.path, r.idLine, r.idLine, "missing id: " + r.sup}})
			continue
		}
		for visited, minID, cur := map[string]bool{r.id: true}, r.id, targets[0]; r.id != "" && cur.id != ""; {
			if cur.id == r.id {
				if r.id == minID {
					next := targets[0]
					out = append(out, Finding{"lifecycle", "error", r.id, r.scope, fmt.Sprintf("cyclic superseded_by involving %q", r.id), EvidenceRef{r.path, r.supLine, r.supLine, r.id + " -> " + r.sup}, EvidenceRef{next.path, next.supLine, next.supLine, next.id + " -> " + next.sup}})
				}
				break
			}
			if visited[cur.id] || cur.sup == "" || len(lookupMap[cur.sup]) == 0 {
				break
			}
			visited[cur.id], minID, cur = true, min(minID, cur.id), lookupMap[cur.sup][0]
		}
	}
	return out, nil
}

type lineVal struct {
	val  string
	line int
}
type fmMeta struct {
	id, status, sup, scope string
	idLine, supLine        int
	fixRefs                []lineVal
}

func parseFrontmatterMeta(lines []string) (fmMeta, int) {
	if len(lines) < 3 || strings.TrimRight(lines[0], " \t\r") != "---" {
		return fmMeta{}, 0
	}
	end := -1
	for i := 1; i < len(lines) && end < 0; i++ {
		if t := strings.TrimRight(lines[i], " \t\r"); t == "---" || t == "..." {
			end = i
		}
	}
	var doc yaml.Node
	if end < 0 || yaml.Unmarshal([]byte(strings.Join(lines[1:end], "\n")), &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmMeta{}, max(0, end+1)
	}
	var fm fmMeta
	for i := 0; i+1 < len(doc.Content[0].Content); i += 2 {
		k, v := strings.TrimSpace(doc.Content[0].Content[i].Value), doc.Content[0].Content[i+1]
		switch k {
		case "id":
			fm.id, fm.idLine = strings.TrimSpace(v.Value), v.Line+1
		case "status":
			fm.status = strings.TrimSpace(v.Value)
		case "superseded_by":
			fm.sup, fm.supLine = strings.TrimSpace(v.Value), v.Line+1
		case "scope":
			fm.scope = strings.TrimSpace(v.Value)
		case "fix_ref":
			nodes := []*yaml.Node{v}
			if v.Kind == yaml.SequenceNode {
				nodes = v.Content
			}
			for _, c := range nodes {
				if s := strings.TrimSpace(c.Value); s != "" {
					fm.fixRefs = append(fm.fixRefs, lineVal{s, c.Line + 1})
				}
			}
		}
	}
	return fm, end + 1
}

// ExtractRecordIDs returns all frontmatter and kn-rule block IDs defined in a brain/memory Markdown document,
// preserving exact ID casing to match checkLifecycle's case-sensitive ID resolution.
func ExtractRecordIDs(data []byte) []string {
	initCheckRegexes()
	lines, err := readLinesFrom(bytes.NewReader(data))
	if err != nil || len(lines) == 0 {
		return nil
	}
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	fm, bodyStart := parseFrontmatterMeta(lines)
	add(fm.id)
	for i := bodyStart; i < len(lines); i++ {
		if m := knRuleStartRe.FindStringSubmatch(lines[i]); m != nil {
			var blk struct {
				ID string `json:"id"`
			}
			if json.Unmarshal([]byte(m[1]), &blk) == nil {
				add(blk.ID)
			}
		}
	}
	return ids
}

func queryEach(ctx context.Context, db *sql.DB, q string, fn func(*sql.Rows) error, args ...any) error {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
func scanDocs(ctx context.Context, db *sql.DB, pol *checkPolicy, q string, fn func(string, []string)) error {
	return queryEach(ctx, db, q, func(r *sql.Rows) error {
		var p string
		if err := r.Scan(&p); err != nil {
			return err
		}
		if pol.isExcludedInput(p) {
			return nil
		}
		var (
			lines []string
			err   error
		)
		if pol.ov != nil && pol.ov.UntrackedLocalBrain[pol.ovKey(cleanSlash(p))] {
			_, raw, rerr := workspace.ReadNonIgnoredRegularFile(pol.root, pol.canonRoot, cleanSlash(p), extract.MaxTextFileBytes, pol.matcher)
			if rerr == nil {
				lines, err = readLinesFrom(bytes.NewReader(raw))
			} else {
				err = rerr
			}
		} else {
			lines, err = readOverlayLinesPol(pol, p)
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, workspace.ErrIgnoredPath) || errors.Is(err, workspace.ErrSymlinkPath) {
				return nil
			}
			return err
		}
		fn(p, lines)
		return nil
	})
}

func normalizeStagedOverlay(in *StagedOverlay, caseInsensitive bool) *StagedOverlay {
	if in == nil {
		return nil
	}
	normKey := func(k string) string {
		if caseInsensitive {
			return strings.ToLower(k)
		}
		return k
	}
	out := &StagedOverlay{
		Blobs:               make(map[string][]byte, len(in.Blobs)),
		Deletes:             make(map[string]bool, len(in.Deletes)),
		DeletedRecordIDs:    make(map[string]bool, len(in.DeletedRecordIDs)),
		UntrackedLocalBrain: make(map[string]bool, len(in.UntrackedLocalBrain)),
		TrackedStage0:       make(map[string]bool, len(in.TrackedStage0)),
		IgnoreMatcher:       in.IgnoreMatcher,
		FallbackReader:      in.FallbackReader,
	}
	for k, ok := range in.UntrackedLocalBrain {
		if !ok {
			continue
		}
		if ck := cleanStagedPath(k); ck != "" {
			out.UntrackedLocalBrain[normKey(ck)] = true
		}
	}
	for k, ok := range in.TrackedStage0 {
		if !ok {
			continue
		}
		if ck := cleanStagedPath(k); ck != "" {
			out.TrackedStage0[normKey(ck)] = true
		}
	}
	for k, v := range in.Blobs {
		if ck := cleanStagedPath(k); ck != "" {
			out.Blobs[normKey(ck)] = v
		}
	}
	for k, del := range in.Deletes {
		if !del {
			continue
		}
		if ck := cleanStagedPath(k); ck != "" {
			nk := normKey(ck)
			// On case-insensitive filesystems, a case-only staged rename (e.g. Foo.md -> foo.md)
			// emits both a deletion of the old casing and a live stage-0 entry for the new casing;
			// the live stage-0 file MUST win over the old-casing delete so anchor_drift never false-fires.
			if _, hasBlob := out.Blobs[nk]; !hasBlob && !out.TrackedStage0[nk] {
				out.Deletes[nk] = true
			}
		}
	}
	for id, del := range in.DeletedRecordIDs {
		if !del {
			continue
		}
		if cid := strings.TrimSpace(id); cid != "" {
			out.DeletedRecordIDs[cid] = true
		}
	}
	return out
}

func isSafeStagedRelPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, '\x00') || strings.Contains(rel, ":") {
		return false
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return false
	}
	return true
}

func readOverlayLinesPol(pol *checkPolicy, rel string) ([]string, error) {
	clean := cleanSlash(rel)
	if pol.ov != nil {
		clean = cleanStagedPath(rel)
	}
	if pol.matcher != nil {
		if err := pol.matcher.EnsurePath(clean); err != nil || pol.matcher.Match(clean, false) {
			return nil, workspace.ErrIgnoredPath
		}
	}
	if pol.ov != nil {
		key := pol.ovKey(clean)
		if b, ok := pol.ov.Blobs[key]; ok {
			return readLinesFrom(bytes.NewReader(b))
		}
		if pol.ov.Deletes[key] {
			return nil, os.ErrNotExist
		}
		if pol.ov.FallbackReader != nil && clean != "" {
			b, inIndex, err := pol.ov.FallbackReader(clean)
			if err != nil {
				return nil, err
			}
			if inIndex {
				return readLinesFrom(bytes.NewReader(b))
			}
		}
	}
	_, raw, err := workspace.ReadNonIgnoredRegularFile(pol.root, pol.canonRoot, clean, extract.MaxTextFileBytes, pol.matcher)
	if err != nil {
		return nil, err
	}
	return readLinesFrom(bytes.NewReader(raw))
}
func normIdent(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch r {
		case 'İ', 'I', 'ı':
			b.WriteByte('i')
		case 'Ğ', 'ğ':
			b.WriteByte('g')
		case 'Ü', 'ü':
			b.WriteByte('u')
		case 'Ş', 'ş':
			b.WriteByte('s')
		case 'Ö', 'ö':
			b.WriteByte('o')
		case 'Ç', 'ç':
			b.WriteByte('c')
		default:
			if lr := unicode.ToLower(r); (lr >= 'a' && lr <= 'z') || (lr >= '0' && lr <= '9') {
				b.WriteRune(lr)
			}
		}
	}
	return b.String()
}
func normScope(s string) string {
	low := strings.ToLower(strings.TrimSpace(s))
	if a := scopeAliases[low]; a != "" {
		return a
	}
	return low
}
func cleanSlash(p string) string {
	// Preserve leading/trailing whitespace and POSIX literal backslashes (filepath.ToSlash only
	// converts '\' on Windows) so distinct Git paths never collapse to the same key.
	if s := strings.TrimPrefix(filepath.ToSlash(p), "./"); s != "" && s != "." {
		return path.Clean(s)
	}
	return ""
}

// cleanStagedPath normalizes a Git stage-0 path (always '/'-delimited across OSes) without
// converting literal '\' characters or trimming whitespace so distinct Git entries never collide.
func cleanStagedPath(p string) string {
	if s := strings.TrimPrefix(p, "./"); s != "" && s != "." {
		return path.Clean(s)
	}
	return ""
}
func stripLocSuffix(ref string) string {
	if i := strings.IndexAny(ref, "#:"); i > 0 && len(ref) > i+1 && (ref[i+1] == 'L' || (ref[i+1] >= '0' && ref[i+1] <= '9')) {
		return ref[:i]
	}
	return ref
}
func insideAnySpan(pos int, spans [][]int) bool {
	for _, sp := range spans {
		if pos >= sp[0] && pos < sp[1] {
			return true
		}
	}
	return false
}
func isTestCodeFile(fp string) bool {
	b := path.Base(strings.ToLower(cleanSlash(fp)))
	return strings.HasSuffix(b, "_test.go") || strings.HasSuffix(b, ".test.ts") || strings.HasSuffix(b, ".spec.ts") ||
		strings.HasSuffix(b, ".test.tsx") || strings.HasSuffix(b, ".spec.tsx") || strings.HasSuffix(b, ".test.js") ||
		strings.HasSuffix(b, ".spec.js") || strings.HasSuffix(b, ".test.jsx") || strings.HasSuffix(b, ".spec.jsx") ||
		(strings.HasPrefix(b, "test_") && strings.HasSuffix(b, ".py")) || strings.HasSuffix(b, "_test.py") ||
		strings.HasSuffix(b, ".tests.ps1")
}
func looksLikeProjectPath(s string) bool {
	low := strings.ToLower(s)
	if !strings.Contains(s, "/") {
		return codeExts[path.Ext(low)]
	}
	if pathExts[path.Ext(low)] {
		return true
	}
	for _, pref := range knownRoots {
		if strings.HasPrefix(low, pref) {
			return true
		}
	}
	return false
}
func envKeySimilarity(a, b string) int {
	pa, pb, set, sc := strings.Split(strings.ToUpper(a), "_"), strings.Split(strings.ToUpper(b), "_"), map[string]bool{}, 0
	for _, t := range pa {
		if len(t) >= 2 {
			set[t] = true
		}
	}
	for _, t := range pb {
		if set[t] {
			sc += 2
		}
	}
	if len(pa) > 0 && len(pb) > 0 && pa[0] == pb[0] {
		sc++
	}
	return sc
}
func scanNonFenced(lines []string, start int, fn func(int, string)) {
	initCheckRegexes()
	var fenceChar byte
	inFence, fenceLen := false, 0
	for i := start; i < len(lines); i++ {
		if m := fenceRe.FindStringSubmatch(lines[i]); m != nil {
			tok, rest := m[1], m[2]
			if !inFence {
				if tok[0] != '`' || !strings.ContainsRune(rest, '`') {
					inFence, fenceChar, fenceLen = true, tok[0], len(tok)
					continue
				}
			} else if tok[0] == fenceChar && len(tok) >= fenceLen && strings.TrimSpace(rest) == "" {
				inFence = false
				continue
			}
		}
		if !inFence {
			fn(i+1, lines[i])
		}
	}
}
func sanitizeCheckSnippet(s string) string {
	clean, blocked, _ := security.SanitizeText(s)
	if blocked {
		return "[REDACTED]"
	}
	// Defense-in-depth: redact standalone opaque Base64/ASN.1 PEM body lines copied outside
	// BEGIN/END blocks anywhere in check findings (EvidenceA, EvidenceB, Message, Key, Scope).
	if asn1PEMBodyRe.MatchString(clean) || security.LooksLikeOpaquePEMBody(clean) {
		return "[REDACTED]"
	}
	if strings.ContainsAny(clean, "\r\n \t") {
		for _, tok := range strings.Fields(clean) {
			if asn1PEMBodyRe.MatchString(tok) || security.LooksLikeOpaquePEMBody(tok) {
				return "[REDACTED]"
			}
		}
	}
	return trimExcerpt(clean, 120)
}

func sanitizeCheckPath(p string) string {
	clean, blocked, _ := security.SanitizeText(p)
	if blocked {
		return "[REDACTED]"
	}
	return clean
}

type sanitizedErr struct {
	orig error
	msg  string
}

func (e sanitizedErr) Error() string { return e.msg }
func (e sanitizedErr) Unwrap() error { return e.orig }

func sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if clean, blocked, _ := security.SanitizeText(msg); blocked {
		return sanitizedErr{orig: err, msg: "[REDACTED]"}
	} else if clean != msg {
		return sanitizedErr{orig: err, msg: clean}
	}
	return err
}

func readLinesFrom(r io.Reader) ([]string, error) {
	const maxOverlayLineBytes = extract.MaxTextFileBytes
	data, err := io.ReadAll(io.LimitReader(r, maxOverlayLineBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxOverlayLineBytes {
		return nil, fmt.Errorf("overlay source: %w (%d bytes)", workspace.ErrFileTooLarge, maxOverlayLineBytes)
	}
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(string(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})), "\r\n", "\n"), "\r", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		return lines[:len(lines)-1], nil
	}
	return lines, nil
}
func trimExcerpt(s string, maxChars int) string {
	if s = strings.TrimSpace(s); len(s) <= maxChars {
		return s
	}
	if maxChars <= 3 {
		return s[:max(0, maxChars)]
	}
	cut := maxChars - 3
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}
