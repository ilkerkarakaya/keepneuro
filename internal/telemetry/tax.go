package telemetry

import (
	"encoding/json"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

const (
	ruleMarkerPrefix    = "<!-- kn-rule:start "
	ruleMarkerSuffix    = " -->"
	maxTaxFileBytes     = 256 * 1024
	taxOverlapThreshold = 0.45
	taxContainThreshold = 0.65
)

type instructionCandidate struct {
	path    string
	harness string
}

var instructionFileCandidates = []instructionCandidate{
	{path: "CLAUDE.md", harness: "claude"},
	{path: "AGENTS.md", harness: "codex"},
	{path: "GEMINI.md", harness: "gemini"},
	{path: ".cursorrules", harness: "cursor"},
	{path: ".github/copilot-instructions.md", harness: "copilot"},
}

var taxStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "into": true, "only": true, "must": true, "should": true, "when": true,
	"use": true, "using": true, "all": true, "not": true, "are": true, "was": true,
	"have": true, "has": true, "can": true, "will": true, "your": true, "you": true,
	"our": true, "any": true, "each": true, "also": true, "before": true, "after": true,
	"bir": true, "ile": true, "icin": true, "için": true, "veya": true, "gibi": true, "olan": true,
	"olarak": true, "tum": true, "tüm": true, "her": true, "daha": true, "sonra": true, "once": true,
	"önce": true, "uzere": true, "üzere": true, "ancak": true, "cunku": true, "çünkü": true,
}

// InstructionSection summarizes one heading section inside an always-loaded instruction file.
type InstructionSection struct {
	Heading            string  `json:"heading"`
	LineStart          int     `json:"line_start"`
	LineEnd            int     `json:"line_end"`
	Tokens             int     `json:"tokens"`
	DuplicatesMemoryID string  `json:"duplicates_memory_id,omitempty"`
	OverlapTokens      int     `json:"overlap_tokens,omitempty"`
	OverlapScore       float64 `json:"overlap_score,omitempty"`
}

// InstructionFileReport summarizes one always-loaded instruction file's token footprint.
type InstructionFileReport struct {
	Path          string               `json:"path"`
	Harness       string               `json:"harness"`
	Bytes         int64                `json:"bytes"`
	Tokens        int                  `json:"tokens"`
	OverlapTokens int                  `json:"overlap_tokens,omitempty"`
	Truncated     bool                 `json:"truncated,omitempty"`
	Sections      []InstructionSection `json:"sections,omitempty"`
}

// InstructionTaxReport quantifies always-loaded instruction-file token tax and overlap with brain/memory/.
type InstructionTaxReport struct {
	ProjectRoot            string                  `json:"project_root"`
	Files                  []InstructionFileReport `json:"files,omitempty"`
	HarnessTokensPerTurn   map[string]int          `json:"harness_tokens_per_turn,omitempty"`
	TotalTokensPerTurn     int                     `json:"total_tokens_per_turn"`
	DuplicateTokensPerTurn int                     `json:"duplicate_tokens_per_turn"`
	EstimatedSavings20Turn int                     `json:"estimated_savings_20_turns"`
}

type activeMemorySig struct {
	id        string
	normTitle string
	tokens    int
	tokenSet  map[string]struct{}
}

// AnalyzeInstructionTax inspects standard always-loaded instruction files inside projectRoot
// on demand (zero hot-path cost) and flags sections overlapping active brain/memory/ records.
// Per-harness totals are reported separately because each harness loads its own instruction file.
func AnalyzeInstructionTax(projectRoot string) (InstructionTaxReport, error) {
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return InstructionTaxReport{}, err
	}
	rootHandle, err := os.OpenRoot(canonRoot)
	if err != nil {
		return InstructionTaxReport{}, err
	}
	defer rootHandle.Close()

	matcher, err := workspace.NewIgnoreMatcherForRoot(rootHandle, canonRoot, nil)
	if err != nil {
		return InstructionTaxReport{}, err
	}
	memSigs := loadActiveMemorySignatures(canonRoot, rootHandle, matcher)
	rep := InstructionTaxReport{
		ProjectRoot:          canonRoot,
		HarnessTokensPerTurn: map[string]int{},
	}
	maxHarnessToks := 0
	maxHarnessOverlap := 0
	for _, cand := range instructionFileCandidates {
		_, f, fi, oerr := workspace.OpenNonIgnoredRegularFile(rootHandle, canonRoot, cand.path, 0, matcher)
		if oerr != nil {
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, maxTaxFileBytes+1))
		_ = f.Close()
		if rerr != nil {
			continue
		}
		truncated := false
		if len(raw) > maxTaxFileBytes {
			raw = raw[:maxTaxFileBytes]
			truncated = true
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		fileToks := estimateTaxTokens(text)
		sections := splitInstructionSections(text)
		fileOverlap := 0
		for i := range sections {
			if id, overlapToks, score := bestMemoryOverlap(sections[i].Heading, sections[i].rawText, sections[i].Tokens, memSigs); id != "" {
				sections[i].DuplicatesMemoryID = sanitizeDoctorText(id)
				sections[i].OverlapTokens = overlapToks
				sections[i].OverlapScore = math.Round(score*100) / 100
				fileOverlap += overlapToks
			}
			sections[i].Heading = sanitizeDoctorText(sections[i].Heading)
		}
		outSecs := make([]InstructionSection, len(sections))
		for i, s := range sections {
			outSecs[i] = s.InstructionSection
		}
		rep.Files = append(rep.Files, InstructionFileReport{
			Path:          cand.path,
			Harness:       cand.harness,
			Bytes:         fi.Size(),
			Tokens:        fileToks,
			OverlapTokens: fileOverlap,
			Truncated:     truncated,
			Sections:      outSecs,
		})
		rep.HarnessTokensPerTurn[cand.harness] += fileToks
		if rep.HarnessTokensPerTurn[cand.harness] > maxHarnessToks {
			maxHarnessToks = rep.HarnessTokensPerTurn[cand.harness]
		}
		if fileOverlap > maxHarnessOverlap {
			maxHarnessOverlap = fileOverlap
		}
	}
	if len(rep.HarnessTokensPerTurn) == 0 {
		rep.HarnessTokensPerTurn = nil
	}
	// Report single-harness ceiling (not summed across unrelated harnesses) so per-turn figures are never inflated.
	rep.TotalTokensPerTurn = maxHarnessToks
	rep.DuplicateTokensPerTurn = maxHarnessOverlap
	rep.EstimatedSavings20Turn = maxHarnessOverlap * 20
	return rep, nil
}

type parsedSection struct {
	InstructionSection
	rawText string
}

func splitInstructionSections(text string) []parsedSection {
	lines := strings.Split(text, "\n")
	var out []parsedSection
	curHeading := "(preamble)"
	curStart := 1
	var curLines []string

	flush := func(endLine int) {
		body := strings.TrimSpace(strings.Join(curLines, "\n"))
		if body == "" {
			return
		}
		out = append(out, parsedSection{
			InstructionSection: InstructionSection{
				Heading:   curHeading,
				LineStart: curStart,
				LineEnd:   endLine,
				Tokens:    estimateTaxTokens(body),
			},
			rawText: body,
		})
	}

	inFence := false
	var fenceChar byte
	fenceLen := 0
	for idx, line := range lines {
		lineNo := idx + 1
		trimmed := strings.TrimSpace(line)
		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			ch := trimmed[0]
			n := 0
			for n < len(trimmed) && trimmed[n] == ch {
				n++
			}
			if n >= 3 {
				rest := trimmed[n:]
				if !inFence {
					if ch != '`' || !strings.ContainsRune(rest, '`') {
						inFence = true
						fenceChar = ch
						fenceLen = n
					}
				} else if ch == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "" {
					inFence = false
				}
			}
		}
		if !inFence && strings.HasPrefix(trimmed, "#") {
			hashes := 0
			for hashes < len(trimmed) && trimmed[hashes] == '#' {
				hashes++
			}
			if hashes >= 1 && hashes <= 3 && hashes < len(trimmed) && (trimmed[hashes] == ' ' || trimmed[hashes] == '\t') {
				if len(curLines) > 0 {
					flush(lineNo - 1)
				}
				curHeading = strings.TrimSpace(strings.TrimRight(trimmed[hashes:], "# "))
				curStart = lineNo
				curLines = []string{line}
				continue
			}
		}
		curLines = append(curLines, line)
	}
	if len(curLines) > 0 {
		flush(len(lines))
	}
	return out
}

func loadActiveMemorySignatures(canonRoot string, rootHandle *os.Root, matcher *workspace.IgnoreMatcher) []activeMemorySig {
	activeDir, berr := schema.ResolveBrainDir(canonRoot)
	if berr != nil {
		return nil
	}
	memRel := schema.BrainMemoryRel(activeDir)
	for _, relDir := range []string{activeDir, filepath.Join(activeDir, "memory")} {
		fi, err := rootHandle.Lstat(relDir)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil
		}
	}
	if matcher != nil && (matcher.EnsurePath(memRel+"/.probe") != nil || matcher.Match(memRel, true)) {
		return nil
	}
	var sigs []activeMemorySig
	_ = fs.WalkDir(rootHandle.FS(), memRel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		slashP := filepath.ToSlash(p)
		if d.IsDir() {
			if matcher != nil && slashP != memRel && (matcher.EnsurePath(slashP+"/.probe") != nil || matcher.Match(slashP, true)) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
			return nil
		}
		if matcher != nil && (matcher.EnsurePath(slashP) != nil || matcher.Match(slashP, false)) {
			return nil
		}
		f, oerr := rootHandle.Open(filepath.FromSlash(p))
		if oerr != nil {
			return nil
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, maxDoctorMemoryBytes))
		_ = f.Close()
		if rerr != nil || len(raw) == 0 {
			return nil
		}
		content := strings.ReplaceAll(string(raw), "\r\n", "\n")
		if security.ContainsSecret(content) {
			return nil
		}
		sigs = append(sigs, parseMemorySigsFromContent(content)...)
		return nil
	})
	sort.Slice(sigs, func(i, j int) bool { return sigs[i].id < sigs[j].id })
	return sigs
}

func parseMemorySigsFromContent(content string) []activeMemorySig {
	lines := strings.Split(content, "\n")
	if len(lines) >= 3 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if t := strings.TrimSpace(lines[i]); t == "---" || t == "..." {
				var rec schema.MemoryRecordV2
				if yaml.Unmarshal([]byte(strings.Join(lines[1:i], "\n")), &rec) == nil {
					if sig, ok := buildMemorySig(rec, strings.Join(lines[i+1:], "\n")); ok {
						return []activeMemorySig{sig}
					}
				}
				break
			}
		}
	}
	var out []activeMemorySig
	for off := 0; ; {
		s := strings.Index(content[off:], ruleMarkerPrefix)
		if s < 0 {
			break
		}
		mStart := off + s + len(ruleMarkerPrefix)
		e := strings.Index(content[mStart:], ruleMarkerSuffix)
		if e < 0 {
			break
		}
		var rec schema.MemoryRecordV2
		if json.Unmarshal([]byte(content[mStart:mStart+e]), &rec) == nil {
			bodyStart := mStart + e + len(ruleMarkerSuffix)
			bodyEnd := strings.Index(content[bodyStart:], "<!-- kn-rule:end -->")
			body := ""
			if bodyEnd >= 0 {
				body = content[bodyStart : bodyStart+bodyEnd]
			}
			if sig, ok := buildMemorySig(rec, body); ok {
				out = append(out, sig)
			}
		}
		off = mStart + e + len(ruleMarkerSuffix)
	}
	return out
}

func buildMemorySig(rec schema.MemoryRecordV2, body string) (activeMemorySig, bool) {
	id := strings.TrimSpace(rec.ID)
	if id == "" {
		return activeMemorySig{}, false
	}
	st := strings.ToLower(strings.TrimSpace(rec.Status))
	if st == "superseded" || st == "deprecated" {
		return activeMemorySig{}, false
	}
	full := strings.TrimSpace(rec.Title + "\n" + body)
	toks := tokenizeTaxText(rec.Title + " " + strings.Join(rec.Tags, " ") + " " + body)
	if len(toks) < 3 {
		return activeMemorySig{}, false
	}
	return activeMemorySig{
		id:        id,
		normTitle: normalizeTaxHeading(rec.Title),
		tokens:    estimateTaxTokens(full),
		tokenSet:  toks,
	}, true
}

func bestMemoryOverlap(heading, rawText string, secTokens int, memSigs []activeMemorySig) (string, int, float64) {
	if len(memSigs) == 0 {
		return "", 0, 0
	}
	secToks := tokenizeTaxText(heading + " " + rawText)
	if len(secToks) < 3 {
		return "", 0, 0
	}
	normHead := normalizeTaxHeading(heading)
	bestID := ""
	bestOverlapToks := 0
	bestScore := 0.0
	for _, m := range memSigs {
		inter := 0
		for k := range secToks {
			if _, ok := m.tokenSet[k]; ok {
				inter++
			}
		}
		if inter == 0 {
			continue
		}
		jacc := float64(inter) / float64(len(secToks)+len(m.tokenSet)-inter)
		minSz := min(len(secToks), len(m.tokenSet))
		contain := float64(inter) / float64(minSz)
		// Guard containment so a tiny 4-word memory record cannot claim a 300-word section as 100% duplicate.
		sizeRatioOK := len(secToks) <= 3*len(m.tokenSet) && len(m.tokenSet) <= 3*len(secToks)
		exactTitle := normHead != "" && m.normTitle != "" && normHead == m.normTitle
		score := jacc
		if sizeRatioOK && contain > score {
			score = contain
		}
		if exactTitle && score < 0.85 {
			score = 0.85
		}
		if (jacc >= taxOverlapThreshold || (sizeRatioOK && minSz >= 4 && contain >= taxContainThreshold) || exactTitle) && score > bestScore {
			bestID = m.id
			bestScore = score
			bestOverlapToks = min(secTokens, m.tokens)
			if bestOverlapToks < 1 {
				bestOverlapToks = secTokens
			}
		}
	}
	return bestID, bestOverlapToks, bestScore
}

func normalizeTaxHeading(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

func tokenizeTaxText(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(tok) >= 3 && !taxStopwords[tok] {
			out[tok] = struct{}{}
		}
	}
	return out
}

func estimateTaxTokens(text string) int {
	n := len(strings.TrimSpace(text))
	if n == 0 {
		return 0
	}
	t := int(math.Ceil(float64(n) / 3.5))
	if t < 1 {
		return 1
	}
	return t
}
