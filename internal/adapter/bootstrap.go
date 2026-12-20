package adapter

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	maxBootstrapCommits = 100
	maxBootstrapRecords = 5
	maxBootstrapEvFiles = 3
)

var (
	bootstrapRegexOnce    sync.Once
	bootstrapSolvedRe     *regexp.Regexp
	bootstrapDecisionRe   *regexp.Regexp
	bootstrapConventional *regexp.Regexp
)

func initBootstrapRegexes() {
	bootstrapRegexOnce.Do(func() {
		bootstrapSolvedRe = regexp.MustCompile(`(?i)\b(?:revert|hotfix|postmortem|security\s+fix|regression\s+fix)\b`)
		bootstrapDecisionRe = regexp.MustCompile(`(?i)\bbreaking\s+change\b`)
		bootstrapConventional = regexp.MustCompile(`(?i)^(?:feat|fix|refactor|perf|chore)(?:\([^)]+\))?!:`)
	})
}

type gitBootstrapCommit struct {
	hash    string
	subject string
	body    string
	files   []string
}

// bootstrapGitHistory scans up to 100 recent non-merge commits on a verified git repo
// and persists up to 5 high-signal revert/hotfix/breaking-change records whose evidence
// files are tracked in HEAD and clean relative to HEAD, with real SHA-256 evidence_hashes
// and fail-closed sanitization.
func bootstrapGitHistory(ctx context.Context, canonRoot string) ([]string, string) {
	initBootstrapRegexes()
	if _, _, _, ok := workspace.ResolveVerifiedGitCommonDir(canonRoot); !ok {
		return nil, "--bootstrap specified but no verified .git repository found; skipped git history bootstrap"
	}
	gctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := workspace.OfflineGitCommand(gctx, canonRoot, "log",
		fmt.Sprintf("-n%d", maxBootstrapCommits),
		"--no-merges",
		"--name-only",
		"--pretty=format:%x1e%H%x1f%s%x1f%b%x1f",
	)
	out, err := cmd.Output()
	if err != nil {
		return nil, "git log failed during --bootstrap; skipped git history bootstrap"
	}
	commits := parseBootstrapGitLog(string(out))
	if len(commits) == 0 {
		return nil, ""
	}
	ignoreMatcher, err := workspace.NewIgnoreMatcher(canonRoot)
	if err != nil {
		return nil, "failed to load ignore rules during --bootstrap; skipped fail-closed"
	}

	headTracked, herr := loadGitTrackedPaths(ctx, canonRoot)
	if herr != nil {
		return nil, "git ls-tree failed during --bootstrap; skipped fail-closed"
	}
	dirtyPaths, derr := loadGitDirtyPaths(ctx, canonRoot)
	if derr != nil {
		return nil, "git status failed during --bootstrap; skipped fail-closed"
	}

	existingIDs := map[string]bool{}
	existingKeys := map[string]bool{}
	if recs, lerr := memory.LoadRecords(canonRoot); lerr == nil {
		for _, r := range recs {
			if r.Record.ID != "" {
				existingIDs[r.Record.ID] = true
			}
			if r.Record.IdempotencyKey != "" {
				existingKeys[r.Record.IdempotencyKey] = true
			}
		}
	}

	var written []string
	for _, c := range commits {
		if len(written) >= maxBootstrapRecords {
			break
		}
		kind := classifyBootstrapCommit(c.subject, c.body)
		if kind == "" {
			continue
		}
		if len(c.hash) < 8 {
			continue
		}
		shortHash := strings.ToLower(c.hash[:8])
		prefix := "sol-git-"
		if kind == "decision" {
			prefix = "dec-git-"
		}
		recID := prefix + shortHash
		idemKey := "git-bootstrap:" + strings.ToLower(c.hash)
		if existingIDs[recID] || existingKeys[idemKey] {
			continue
		}

		// Keep only non-brain, non-ignored files that are tracked in HEAD and clean relative to HEAD.
		var evs []schema.EvidenceV2
		evHashes := map[string]string{}
		for _, f := range c.files {
			if len(evs) >= maxBootstrapEvFiles {
				break
			}
			rel := cleanCanonicalRel(f)
			if rel == "" || schema.IsBrainPathFor(rel, schema.ActiveBrainDirOrDefault(canonRoot)) {
				continue
			}
			if !headTracked[rel] {
				continue
			}
			if dirtyPaths[rel] {
				continue
			}
			if err := ignoreMatcher.EnsurePath(rel); err != nil || ignoreMatcher.Match(rel, false) {
				continue
			}
			validOne, verr := memory.ValidateEvidencePaths(canonRoot, []string{rel})
			if verr != nil || len(validOne) == 0 {
				continue
			}
			evs = append(evs, validOne[0])
			if validOne[0].SHA256 != "" {
				evHashes[validOne[0].Path] = validOne[0].SHA256
			}
		}
		if len(evs) == 0 {
			continue
		}

		cleanSubj, blkS, _ := security.SanitizeText(c.subject)
		if blkS || strings.TrimSpace(cleanSubj) == "" {
			continue
		}
		bodyText := fmt.Sprintf("Bootstrapped from git commit `%s`: %s", shortHash, strings.TrimSpace(cleanSubj))
		if trimmedBody := strings.TrimSpace(c.body); trimmedBody != "" {
			cleanBody, blkB, _ := security.SanitizeText(trimmedBody)
			if blkB {
				continue
			}
			cleanBody = truncateStringRunes(strings.Join(strings.Fields(cleanBody), " "), 360)
			if cleanBody != "" {
				bodyText += "\n\n" + cleanBody
			}
		}

		title := truncateStringRunes(strings.Join(strings.Fields(cleanSubj), " "), 80)
		rel, err := memory.WriteRecord(canonRoot, schema.MemoryRecordV2{
			ID:             recID,
			Kind:           kind,
			Title:          title,
			Status:         "active",
			Autonomy:       "bootstrap",
			IdempotencyKey: idemKey,
			Tags:           []string{"git-bootstrap"},
			Evidence:       evs,
			EvidenceHashes: evHashes,
		}, bodyText)
		if err != nil {
			continue
		}
		existingIDs[recID] = true
		existingKeys[idemKey] = true
		written = append(written, rel)
	}
	return written, ""
}

func loadGitTrackedPaths(ctx context.Context, canonRoot string) (map[string]bool, error) {
	gctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := workspace.OfflineGitCommand(gctx, canonRoot, "ls-tree", "-r", "--name-only", "-z", "HEAD").Output()
	if err != nil {
		return nil, err
	}
	res := map[string]bool{}
	for _, entry := range strings.Split(string(out), "\x00") {
		if rel := cleanCanonicalRel(entry); rel != "" {
			res[rel] = true
		}
	}
	return res, nil
}

func loadGitDirtyPaths(ctx context.Context, canonRoot string) (map[string]bool, error) {
	gctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := workspace.OfflineGitCommand(gctx, canonRoot, "status", "--porcelain", "-z").Output()
	if err != nil {
		return nil, err
	}
	res := map[string]bool{}
	parts := strings.Split(string(out), "\x00")
	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if len(entry) < 4 {
			continue
		}
		p := cleanCanonicalRel(entry[3:])
		if p != "" {
			res[p] = true
		}
		// Renamed/copied entries in porcelain -z have a second NUL-delimited path.
		if entry[0] == 'R' || entry[0] == 'C' || entry[1] == 'R' || entry[1] == 'C' {
			i++
			if i < len(parts) {
				if orig := cleanCanonicalRel(parts[i]); orig != "" {
					res[orig] = true
				}
			}
		}
	}
	return res, nil
}

func classifyBootstrapCommit(subject, body string) string {
	combined := strings.TrimSpace(subject + "\n" + body)
	if bootstrapSolvedRe.MatchString(combined) {
		return "solved"
	}
	if bootstrapConventional.MatchString(strings.TrimSpace(subject)) || bootstrapDecisionRe.MatchString(combined) {
		return "decision"
	}
	return ""
}

func parseBootstrapGitLog(raw string) []gitBootstrapCommit {
	var out []gitBootstrapCommit
	for _, rec := range strings.Split(raw, "\x1e") {
		if strings.TrimSpace(rec) == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 4)
		if len(parts) < 4 {
			continue
		}
		hash := strings.TrimSpace(parts[0])
		subj := strings.TrimSpace(parts[1])
		body := strings.TrimSpace(parts[2])
		var files []string
		seen := map[string]bool{}
		for _, line := range strings.Split(parts[3], "\n") {
			f := strings.TrimSpace(strings.ReplaceAll(line, `\`, "/"))
			if f != "" && !seen[f] {
				seen[f] = true
				files = append(files, f)
			}
		}
		if hash != "" && subj != "" && len(files) > 0 {
			out = append(out, gitBootstrapCommit{hash: hash, subject: subj, body: body, files: files})
		}
	}
	return out
}
