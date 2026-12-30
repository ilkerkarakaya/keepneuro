package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/consistency"
	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/security"
	"github.com/ilkerkarakaya/keepneuro/internal/telemetry"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
)

const (
	HookWatchdog      = 250 * time.Millisecond
	PendingEventsFile = "pending-events.jsonl"
	MaxPendingEvents  = 1000
	maxStdinBytes     = 1 << 20
	// Creating a process can take over half a second when Windows scans the
	// program first. The hook result never waits for it, only the exit does.
	bgStartLimit     = 2 * time.Second
	errorMatchMargin = 1.8
)

var (
	hookWatchdog              = HookWatchdog
	hookExecuteTestHook       func() // nil in production; test seam for panic recovery tests
	hookBeforeReserveTestHook func() // nil in production; test seam for watchdog phantom-delivery tests
	hookLateReconcileDoneHook func() // nil in production; test seam to observe late-write reconciliation
	spawnBgSync               = func(bin, root string) error {
		base := strings.ToLower(filepath.Base(bin))
		if strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe") {
			return nil
		}
		return index.SpawnBackgroundSync(bin, root)
	}
	resolveExecutable = os.Executable
	protocolRegexOnce sync.Once
	testCmdRe         *regexp.Regexp
	testNameRe        *regexp.Regexp
	exitCodeRe        *regexp.Regexp
	noTestRunRe       *regexp.Regexp
	applyPatchPathRe  *regexp.Regexp
	writeTools        = map[string]bool{
		"edit": true, "write": true, "multiedit": true, "notebookedit": true,
		"edit_file": true, "write_file": true, "write_to_file": true,
		"replace_file_content": true, "multi_replace_file_content": true,
		"create_file": true, "delete_file": true, "apply_patch": true, "patch": true,
		"str_replace": true, "str_replace_editor": true, "insert_file": true,
		"modify_file": true, "file_edit": true, "file_write": true,
	}
)

func initProtocolRegexes() {
	protocolRegexOnce.Do(func() {
		testCmdRe = regexp.MustCompile(`(?i)^(?:[a-z_][a-z0-9_]*=[^\s"']+\s+)*(?:(?:go|cargo|npm|pnpm|bun|dotnet|make)\s+test|(?:python3?\s+-m\s+)?(?:pytest|unittest)|(?:npx\s+)?(?:vitest|jest|mocha)|rspec|phpunit|ctest)(?:\s|$)`)
		// Listing, compiling or printing a test plan proves nothing about the tests.
		noTestRunRe = regexp.MustCompile(`\s--?(?i:list|list-?tests|collect-only|co|no-run|dry-run|help|version|show-only|fixtures|markers)(?:[\s=]|$)|\bgo\s+test\s(?:.*\s)?-(?:c|n|h)(?:[\s=]|$)|\bctest\s(?:.*\s)?-N(?:\s|$)|\bvitest\s+list(?:\s|$)`)
		testNameRe = regexp.MustCompile(`\b(Test[A-Z][A-Za-z0-9_/-]*|test_[a-z0-9_]+)\b`)
		exitCodeRe = regexp.MustCompile(`(?i)\bexit\s*(?:code|status)\s*[:=]?\s*(\d+)\b`)
		applyPatchPathRe = regexp.MustCompile(`(?m)^\*\*\* (?:(?:Update|Add|Delete) File|Move to): ([^\r\n]+)\r?$`)
	})
}

type lateWriteMeta struct {
	stateDir  string
	sessionID string
	turnKey   string
	admitted  []telemetry.DeliveredItem
}

func (m lateWriteMeta) valid() bool {
	return m.stateDir != "" && m.sessionID != "" && m.turnKey != "" && len(m.admitted) > 0
}

func (m lateWriteMeta) reconcile(doneHook func()) {
	defer func() {
		if doneHook != nil {
			doneHook()
		}
	}()
	rctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	u, err := telemetry.OpenContext(rctx, m.stateDir)
	if err != nil {
		return
	}
	defer u.Close()
	if err := u.RecordLateDelivery(rctx, m.sessionID, m.turnKey, m.admitted); err != nil {
		fmt.Fprintf(os.Stderr, "[kn warn] hook late-write reconcile failed: %v\n", err)
	}
}

type hookPendingCommit struct {
	mu       sync.Mutex
	usage    *telemetry.UsageStore
	prepared *telemetry.PreparedCommit
	meta     lateWriteMeta
	done     bool
}

func (p *hookPendingCommit) lateMeta() lateWriteMeta {
	if p == nil {
		return lateWriteMeta{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.meta
}

func (p *hookPendingCommit) commit(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return nil
	}
	p.done = true
	var err error
	if p.prepared != nil {
		err = p.prepared.Commit(ctx)
		p.prepared = nil
	}
	if p.usage != nil {
		_ = p.usage.Close()
		p.usage = nil
	}
	return err
}

func (p *hookPendingCommit) rollbackAndClose() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	p.done = true
	if p.prepared != nil {
		p.prepared.Rollback()
		p.prepared = nil
	}
	if p.usage != nil {
		_ = p.usage.Close()
		p.usage = nil
	}
}

type hookGate struct {
	mu       sync.Mutex
	timedOut bool
	pending  *hookPendingCommit
	deadline time.Time
	bgStart  chan struct{} // closed once the background sync process was created
}

// startBgSync starts the detached sync without using up the hook deadline.
func (g *hookGate) startBgSync(projectRoot string) {
	if g == nil {
		triggerBgSync(projectRoot)
		return
	}
	started := make(chan struct{})
	g.mu.Lock()
	g.bgStart = started
	g.mu.Unlock()
	go func() {
		defer close(started)
		triggerBgSync(projectRoot)
	}()
}

// waitBgStart keeps the process alive until the sync has started. Exiting
// earlier would cancel it, and new files would never reach the index.
func (g *hookGate) waitBgStart() {
	g.mu.Lock()
	started := g.bgStart
	g.mu.Unlock()
	if started == nil {
		return
	}
	select {
	case <-started:
	case <-time.After(bgStartLimit):
	}
}

func (g *hookGate) stageCommit(p *hookPendingCommit) bool {
	if g == nil || p == nil {
		return false
	}
	g.mu.Lock()
	if g.timedOut {
		g.mu.Unlock()
		p.rollbackAndClose()
		return false
	}
	prev := g.pending
	g.pending = p
	g.mu.Unlock()
	if prev != nil {
		prev.rollbackAndClose()
	}
	return true
}

func (g *hookGate) takePending() *hookPendingCommit {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	p := g.pending
	g.pending = nil
	g.mu.Unlock()
	return p
}

type hookCtx struct {
	canonRoot, stateDir, eventCwd string
	cfg                           schema.Config
	gate                          *hookGate
	worktreeBootstrapped          bool
}

// SyncReport summarizes a synchronous or background workspace sync pass.
type SyncReport struct {
	IndexStats      index.SyncStats `json:"index_stats"`
	EventsProcessed int             `json:"events_processed"`
	MemoryWritten   []string        `json:"memory_written,omitempty"`
}

// HandleHook runs a harness hook under a hard 250ms watchdog, failing open (nil, empty stdout)
// on any error, panic, untrusted repo, cfg.Off, timeout, blocked stdin, or busy lock.
// Buffer ownership is isolated inside the worker goroutine and delivery commits are coordinated
// with hookGate so timeouts never record phantom deliveries in usage.sqlite3.
func HandleHook(ctx context.Context, harness, event, projectRoot string, stdin io.Reader, stdout io.Writer) error {
	return HandleHookWithRegistration(ctx, harness, event, projectRoot, "", stdin, stdout)
}

// HandleHookWithRegistration executes a harness hook with explicit registration source
// ("project", "global", or "plugin"; empty defaults to "project" for v2.4.1 compatibility).
func HandleHookWithRegistration(ctx context.Context, harness, event, projectRoot, registration string, stdin io.Reader, stdout io.Writer) error {
	deadline := time.Now().Add(hookWatchdog)
	wctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	gate := &hookGate{deadline: deadline}
	defer gate.waitBgStart()
	outCh := make(chan []byte, 1)
	go func() {
		defer func() {
			if recover() != nil {
				outCh <- nil
			}
		}()
		var buf bytes.Buffer
		executeHook(wctx, gate, harness, event, projectRoot, registration, stdin, &buf)
		outCh <- buf.Bytes()
	}()
	select {
	case out := <-outCh:
		pending := gate.takePending()
		if pending != nil {
			defer pending.rollbackAndClose()
		}
		commitMargin := min(25*time.Millisecond, hookWatchdog/4)
		writeDeadline := deadline.Add(-commitMargin)
		if stdout != nil && len(out) > 0 && wctx.Err() == nil && time.Now().Before(writeDeadline) {
			gate.mu.Lock()
			canWrite := !gate.timedOut
			gate.mu.Unlock()
			if canWrite {
				// When stdout supports OS-level write deadlines (e.g. *os.File pipes/sockets),
				// run the write synchronously under writeDeadline so the kernel aborts blocked writes
				// with zero late-write goroutine and >= commitMargin left inside wctx for COMMIT.
				var n int
				var werr error
				writeTimedOut := false
				if wd, ok := stdout.(interface{ SetWriteDeadline(time.Time) error }); ok && wd.SetWriteDeadline(writeDeadline) == nil {
					n, werr = stdout.Write(out)
					_ = wd.SetWriteDeadline(time.Time{})
					if errors.Is(werr, os.ErrDeadlineExceeded) {
						writeTimedOut = true
					}
				} else {
					writeCtx, cancelWrite := context.WithDeadline(wctx, writeDeadline)
					type writeRes struct {
						n   int
						err error
					}
					writeCh := make(chan writeRes, 1)
					// Lock-free CAS handshake between writer completion (1) and timeout claim (2):
					// guarantees neither double accounting nor unrecorded late writes if a non-deadline
					// stdout unblocks after watchdog rollback in a long-lived process.
					var writeClaimed atomic.Int32
					lmeta := pending.lateMeta()
					lateDoneHook := hookLateReconcileDoneHook
					go func() {
						wn, err := stdout.Write(out)
						writeCh <- writeRes{n: wn, err: err}
						if !writeClaimed.CompareAndSwap(0, 1) {
							if err == nil && wn == len(out) && lmeta.valid() {
								lmeta.reconcile(lateDoneHook)
							} else if lateDoneHook != nil {
								lateDoneHook()
							}
						}
					}()
					select {
					case wr := <-writeCh:
						writeClaimed.CompareAndSwap(0, 1)
						n, werr = wr.n, wr.err
					case <-writeCtx.Done():
						if writeClaimed.CompareAndSwap(0, 2) {
							writeTimedOut = true
						} else {
							wr := <-writeCh
							n, werr = wr.n, wr.err
						}
					}
					cancelWrite()
				}
				if writeTimedOut {
					gate.mu.Lock()
					gate.timedOut = true
					gate.mu.Unlock()
				} else if werr == nil && n == len(out) && wctx.Err() == nil {
					if pending != nil {
						if cerr := pending.commit(wctx); cerr != nil {
							fmt.Fprintf(os.Stderr, "[kn warn] hook delivery commit failed: %v\n", cerr)
						}
					}
				}
			}
		}
	case <-wctx.Done():
		gate.mu.Lock()
		gate.timedOut = true
		pending := gate.pending
		gate.pending = nil
		gate.mu.Unlock()
		if pending != nil {
			pending.rollbackAndClose()
		}
		return nil
	}
	return nil
}

func executeHook(ctx context.Context, gate *hookGate, harness, event, projectRoot, registration string, stdin io.Reader, stdout io.Writer) {
	if hookExecuteTestHook != nil {
		hookExecuteTestHook()
	}
	reg, regOK := normalizeHookRegistration(registration)
	if !regOK {
		return
	}
	var raw []byte
	if stdin != nil {
		raw, _ = io.ReadAll(io.LimitReader(stdin, maxStdinBytes))
	}
	if ctx.Err() != nil {
		return
	}
	var (
		canonRoot string
		stateDir  string
		eventCwd  string
		cfg       schema.Config
		ht        *workspace.HookTrustContext
		err       error
	)
	explicitRoot := strings.TrimSpace(projectRoot)
	hint, declaredWS, hasHint, ambiguous := extractRootHintForHarness(harness, raw)
	if ambiguous {
		return
	}
	envStateDir := strings.TrimSpace(os.Getenv("KEEPNEURO_STATE_DIR"))
	if explicitRoot != "" && explicitRoot != "." {
		// Explicit --root path: validate trust and enforce the EXACT same project-boundary resolution
		// (stopping at nested .git / brain/ / child trusted repos) as implicit parent-walk, while
		// supporting legitimate subdir hooks such as Antigravity launched in <repo>/sub.
		expCanon, rerr := workspace.ResolveRoot(explicitRoot)
		if rerr != nil || ctx.Err() != nil {
			return
		}
		cfg, err = schema.LoadConfig(expCanon)
		if err != nil || cfg.Off {
			return
		}
		effectiveStateDir := firstNonEmpty(cfg.StateDir, envStateDir)
		ps, hookTrust, trusted := workspace.ResolveHookProject(expCanon, effectiveStateDir, cfg.StateMode)
		if !trusted {
			return
		}
		stateDir = ps.StateDir
		ht = hookTrust
		var hintCanon string
		if hasHint && hint == expCanon {
			hintCanon, eventCwd = expCanon, expCanon
		} else if hasHint {
			var herr error
			hintCanon, herr = workspace.ResolveRoot(hint)
			if herr != nil {
				return
			}
			if !workspace.SameCanonicalRoot(hintCanon, expCanon) {
				ancRoot, _, ok := workspace.FindTrustedAncestor(hintCanon, effectiveStateDir)
				if !ok || !workspace.SameCanonicalRoot(ancRoot, expCanon) {
					return
				}
			}
			eventCwd = hintCanon
		} else {
			eventCwd = expCanon
			if cwd, cerr := os.Getwd(); cerr == nil && cwd != expCanon && strings.TrimSpace(cwd) != "" {
				if cwdCanon, rerr := workspace.ResolveRoot(cwd); rerr == nil && pathWithinRoot(expCanon, cwdCanon) {
					if !workspace.SameCanonicalRoot(cwdCanon, expCanon) {
						ancCwd, _, ok := workspace.FindTrustedAncestor(cwdCanon, effectiveStateDir)
						if !ok || !workspace.SameCanonicalRoot(ancCwd, expCanon) {
							return
						}
					}
					eventCwd = cwdCanon
				}
			}
		}
		if declaredWS != "" && declaredWS != expCanon && declaredWS != hintCanon {
			wsCanon, werr := workspace.ResolveRoot(declaredWS)
			if werr != nil {
				return
			}
			if !workspace.SameCanonicalRoot(wsCanon, expCanon) && (!hasHint || !workspace.SameCanonicalRoot(wsCanon, hintCanon)) {
				ancWS, _, ok := workspace.FindTrustedAncestor(wsCanon, effectiveStateDir)
				if !ok || !workspace.SameCanonicalRoot(ancWS, expCanon) {
					return
				}
			}
		}
		canonRoot = expCanon
	} else {
		// Omitted --root or --root .: resolve verified start dir once and parent-walk to nearest trusted root.
		startDir := hint
		if !hasHint {
			startDir, err = os.Getwd()
			if err != nil || strings.TrimSpace(startDir) == "" {
				return
			}
		}
		startCanon, rerr := workspace.ResolveRoot(startDir)
		if rerr != nil {
			return
		}
		var ok bool
		canonRoot, stateDir, ht, ok = workspace.FindTrustedAncestorCanonicalForHook(startCanon, envStateDir)
		if !ok || ctx.Err() != nil {
			return
		}
		if declaredWS != "" {
			wsCanon, werr := workspace.ResolveRoot(declaredWS)
			if werr != nil {
				return
			}
			if !workspace.SameCanonicalRoot(wsCanon, canonRoot) && !workspace.SameCanonicalRoot(wsCanon, startCanon) {
				ancWS, _, wsOK := workspace.FindTrustedAncestor(wsCanon, envStateDir)
				if !wsOK || !workspace.SameCanonicalRoot(ancWS, canonRoot) {
					return
				}
			} else if !pathWithinRoot(canonRoot, wsCanon) {
				return
			}
		}
		cfg, err = schema.LoadConfig(canonRoot)
		if err != nil || cfg.Off {
			return
		}
		if strings.TrimSpace(cfg.StateDir) != "" && strings.TrimSpace(cfg.StateDir) != envStateDir {
			ps, hookTrust, trusted := workspace.ResolveHookProject(canonRoot, cfg.StateDir, cfg.StateMode)
			if !trusted {
				return
			}
			stateDir = ps.StateDir
			ht = hookTrust
		}
		if pathWithinRoot(canonRoot, startCanon) {
			eventCwd = startCanon
		} else {
			eventCwd = canonRoot
		}
	}
	ctx = workspace.WithHookTrust(ctx, ht)
	if !allowHookRegistrationContext(ctx, stateDir, canonRoot, harness, reg) {
		return
	}
	// Shared worktree bootstrap entry: trigger detached background sync at most once on ANY first
	// hook (HIT, MISS, or PostToolUse) for a fresh linked worktree inheriting trust from its main repo.
	worktreeBootstrapped := false
	if ht != nil && ht.NeedsWorktreeBootstrap {
		gate.startBgSync(canonRoot)
		worktreeBootstrapped = true
	}
	h := hookCtx{canonRoot: canonRoot, stateDir: stateDir, eventCwd: eventCwd, cfg: cfg, gate: gate, worktreeBootstrapped: worktreeBootstrapped}
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "claude", "claude-code":
		_ = handleClaudeHook(ctx, h, event, raw, stdout)
	case "codex", "codex-cli":
		_ = handleCodexHook(ctx, h, event, raw, stdout)
	case "antigravity", "agy":
		_ = handleAntigravityHook(ctx, h, event, raw, stdout)
	}
}

func deliverRecall(ctx context.Context, h hookCtx, sessionID, turnKey, query string, solvedOnly bool) string {
	query = strings.TrimSpace(query)
	if query == "" || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(turnKey) == "" || ctx.Err() != nil {
		return ""
	}
	// Fast zero-SQLite pre-filter: skip opening any DB on chitchat / mechanical edits.
	if !solvedOnly && !retrieval.HasStrictSignal(query) {
		return ""
	}
	// Opening usage.sqlite3 costs as much as the whole search on Windows. Start it together with
	// the index, but ONLY when both databases already exist (> 0 bytes). The snapshot reads
	// and never writes, so a missing or unopened index still leaves no telemetry behind.
	type preUsageRes struct {
		store          *telemetry.UsageStore
		rem            int
		delivered      map[string]string
		deliveredPairs map[[2]string]bool
		turnSeen       bool
		err            error
	}
	nonEmpty := func(name string) bool {
		fi, serr := os.Stat(filepath.Join(h.stateDir, name))
		return serr == nil && fi.Size() > 0
	}
	var preUsageCh chan preUsageRes
	if nonEmpty("index.sqlite3") && nonEmpty("usage.sqlite3") {
		preUsageCh = make(chan preUsageRes, 1)
		go func() {
			sent := false
			var u *telemetry.UsageStore
			defer func() {
				if recover() != nil && !sent {
					if u != nil {
						_ = u.Close()
					}
					preUsageCh <- preUsageRes{err: errors.New("telemetry pre-open panic")}
				}
			}()
			var uerr error
			u, uerr = telemetry.OpenContext(ctx, h.stateDir)
			if uerr != nil {
				sent = true
				preUsageCh <- preUsageRes{err: uerr}
				return
			}
			rem, deliv, pairs, turnSeen, serr := u.SessionSnapshotFull(ctx, sessionID, turnKey, h.cfg.TokenBudgetSession)
			sent = true
			preUsageCh <- preUsageRes{store: u, rem: rem, delivered: deliv, deliveredPairs: pairs, turnSeen: turnSeen, err: serr}
		}()
	}
	var usage *telemetry.UsageStore
	var preUsage *preUsageRes
	claimPreUsage := func() *preUsageRes {
		if preUsage == nil && preUsageCh != nil {
			r := <-preUsageCh
			preUsage = &r
			preUsageCh = nil
		}
		return preUsage
	}
	defer func() {
		if usage != nil {
			_ = usage.Close()
			return
		}
		if r := claimPreUsage(); r != nil && r.store != nil {
			_ = r.store.Close()
		}
	}()

	idx, err := index.OpenReadOnlyContext(ctx, h.stateDir, h.canonRoot)
	if err != nil {
		// Linked git worktrees inherit trust from their main repo before their own .brain/.local/
		// or index.sqlite3 exists; kick off a background sync once if executeHook did not already.
		if !h.worktreeBootstrapped {
			ht := workspace.HookTrustFromContext(ctx)
			if errors.Is(err, os.ErrNotExist) || (ht != nil && ht.NeedsWorktreeBootstrap) {
				h.gate.startBgSync(h.canonRoot)
			}
		}
		return ""
	}
	defer idx.Close()

	opts := retrieval.SearchOpts{
		Query: query, Strict: true, SolvedOnly: solvedOnly, BudgetTokens: h.cfg.TokenBudgetTurn,
		StrictFloor: h.cfg.StrictFloor, VerifyFreshness: true,
	}
	if solvedOnly {
		opts.BudgetTokens, opts.MaxHits = 400, 8
	}
	res, err := retrieval.Search(ctx, idx, opts)
	if err != nil || res.Abstained || len(res.Hits) == 0 {
		reason := res.Reason
		if err != nil {
			reason = "search_error"
		}
		if reason != "" {
			if r := claimPreUsage(); r != nil && r.store != nil {
				_ = r.store.RecordAbstainReason(ctx, reason)
			} else {
				recordAbstainIfUsageExists(ctx, h.stateDir, reason)
			}
		}
		if h.cfg.Debug {
			if err != nil {
				reason = err.Error()
			}
			fmt.Fprintf(os.Stderr, "[kn debug] hook abstain session=%s solvedOnly=%v reason=%s\n", sessionID, solvedOnly, reason)
		}
		return ""
	}

	var rem int
	var delivered map[string]string
	var deliveredPairs map[[2]string]bool
	var turnSeen bool
	if r := claimPreUsage(); r != nil {
		if r.store == nil || r.err != nil {
			return ""
		}
		usage, rem, delivered, deliveredPairs, turnSeen = r.store, r.rem, r.delivered, r.deliveredPairs, r.turnSeen
		r.store = nil
	} else {
		usage, err = telemetry.OpenContext(ctx, h.stateDir)
		if err != nil {
			return ""
		}
		rem, delivered, deliveredPairs, turnSeen, err = usage.SessionSnapshotFull(ctx, sessionID, turnKey, h.cfg.TokenBudgetSession)
		if err != nil {
			return ""
		}
	}
	if turnSeen {
		_ = usage.RecordAbstainReason(ctx, "dedup_or_budget")
		return ""
	}
	if rem <= 0 {
		_ = usage.RecordAbstainReason(ctx, "budget_exhausted")
		return ""
	}
	compactHeader := len(delivered) > 0
	turnBudget := min(h.cfg.TokenBudgetTurn, rem)
	if solvedOnly {
		var solved []schema.RecallHitV2
		for _, hit := range res.Hits {
			if (strings.EqualFold(hit.Kind, "solved") || schema.IsAnyBrainSolvedPath(hit.Path)) &&
				!deliveredPairs[[2]string{hit.RecordID, hit.RecordSHA}] {
				solved = append(solved, hit)
			}
		}
		if len(solved) == 0 || solved[0].Score < h.cfg.StrictFloor || (len(solved) >= 2 && solved[1].Score > 0 && solved[0].Score/solved[1].Score < errorMatchMargin) {
			_ = usage.RecordAbstainReason(ctx, "solved_margin_low")
			return ""
		}
		skipSolved := make(map[string]string, len(delivered))
		for id, sha := range delivered {
			skipSolved[id] = sha
		}
		for _, hit := range res.Hits {
			if deliveredPairs[[2]string{hit.RecordID, hit.RecordSHA}] {
				skipSolved[hit.RecordID] = hit.RecordSHA
			}
		}
		if res.Hits, res.UsedTokens = retrieval.PackHitsWithOptions(solved, retrieval.NormalizeTokens(query), turnBudget, 2, skipSolved, true, compactHeader, true); len(res.Hits) == 0 {
			_ = usage.RecordAbstainReason(ctx, "budget_exhausted")
			return ""
		}
	} else {
		if needsReSearch(res.Hits, deliveredPairs, turnBudget, res.UsedTokens) {
			skipMap := make(map[string]string, len(delivered))
			for id, sha := range delivered {
				skipMap[id] = sha
			}
			for _, hit := range res.Hits {
				if deliveredPairs[[2]string{hit.RecordID, hit.RecordSHA}] {
					skipMap[hit.RecordID] = hit.RecordSHA
				}
			}
			opts.BudgetTokens, opts.SkipIDs, opts.CompactHeader = turnBudget, skipMap, compactHeader
			if res, err = retrieval.Search(ctx, idx, opts); err != nil || res.Abstained || len(res.Hits) == 0 {
				if err == nil && res.Reason != "" {
					_ = usage.RecordAbstainReason(ctx, res.Reason)
				}
				return ""
			}
		}
	}

	// Defense-in-depth: strict hook delivery must never emit unverified hits.
	verifiedHits := res.Hits[:0]
	for _, hit := range res.Hits {
		if hit.Verified {
			verifiedHits = append(verifiedHits, hit)
		}
	}
	res.Hits = verifiedHits
	if len(res.Hits) == 0 {
		_ = usage.RecordAbstainReason(ctx, "unverified_hit")
		return ""
	}

	cands := make([]telemetry.DeliveredItem, len(res.Hits))
	headerText := retrieval.StrictEnvelopeHeader
	if compactHeader {
		headerText = retrieval.CompactEnvelopeHeader
	}
	envelopeOverhead := retrieval.EstimateTokens(headerText) + 2
	for i, hit := range res.Hits {
		cands[i] = telemetry.DeliveredItem{
			RecordID:  hit.RecordID,
			RecordSHA: hit.RecordSHA,
			Tokens:    hit.Tokens,
			Path:      hit.Path,
			LineStart: hit.LineStart,
			LineEnd:   hit.LineEnd,
		}
	}
	if hookBeforeReserveTestHook != nil {
		hookBeforeReserveTestHook()
	}
	if ctx.Err() != nil {
		return ""
	}
	var admitted []telemetry.DeliveredItem
	if h.gate != nil {
		// Hold an uncommitted BEGIN IMMEDIATE SQLite reservation across stdout.Write so concurrent
		// hooks are strictly serialized, locked DBs fail open with zero output, historical A->B->A
		// reverts never emit unrecorded tokens, and broken pipes/timeouts roll back cleanly.
		var prep *telemetry.PreparedCommit
		admitted, prep, err = usage.PrepareReserveWithOverhead(ctx, sessionID, turnKey, cands, envelopeOverhead, h.cfg.TokenBudgetSession)
		if err != nil || len(admitted) == 0 || prep == nil {
			if prep != nil {
				prep.Rollback()
			}
			if err == nil && ctx.Err() == nil {
				_ = usage.RecordAbstainReason(ctx, "dedup_or_budget")
			}
			return ""
		}
		if !h.gate.stageCommit(&hookPendingCommit{
			usage:    usage,
			prepared: prep,
			meta: lateWriteMeta{
				stateDir:  h.stateDir,
				sessionID: sessionID,
				turnKey:   turnKey,
				admitted:  admitted,
			},
		}) {
			usage = nil
			return ""
		}
		usage = nil
	} else {
		admitted, err = usage.ReserveAndRecordWithOverhead(ctx, sessionID, turnKey, cands, envelopeOverhead, h.cfg.TokenBudgetSession)
		if err != nil || len(admitted) == 0 {
			if err == nil {
				_ = usage.RecordAbstainReason(ctx, "dedup_or_budget")
			}
			return ""
		}
	}
	okSet := make(map[[2]string]bool, len(admitted))
	for _, it := range admitted {
		okSet[[2]string{it.RecordID, it.RecordSHA}] = true
	}
	filtered := res.Hits[:0]
	for _, hit := range res.Hits {
		if okSet[[2]string{hit.RecordID, hit.RecordSHA}] {
			filtered = append(filtered, hit)
		}
	}
	res.Hits = filtered
	return retrieval.FormatStrictEnvelopeWithHeader(res, compactHeader)
}

func recordAbstainIfUsageExists(ctx context.Context, stateDir, reason string) {
	if _, err := os.Stat(filepath.Join(stateDir, "usage.sqlite3")); err != nil {
		return
	}
	if u, err := telemetry.OpenContext(ctx, stateDir); err == nil {
		_ = u.RecordAbstainReason(ctx, reason)
		_ = u.Close()
	}
}

func needsReSearch(hits []schema.RecallHitV2, deliveredPairs map[[2]string]bool, turnBudget, used int) bool {
	if used > turnBudget {
		return true
	}
	for _, h := range hits {
		if deliveredPairs[[2]string{h.RecordID, h.RecordSHA}] {
			return true
		}
	}
	return false
}

const pendingEventHMACDomain = "pending-event-v1"

type signedPendingEventLine struct {
	V   int             `json:"v"`
	MAC string          `json:"mac"`
	Raw json.RawMessage `json:"raw"`
}

func formatPendingEventLine(raw []byte, hmacKey, projID string, hmacRequired bool) (string, error) {
	return encodePendingLine(raw, hmacKey, projID, pendingEventHMACDomain, hmacRequired)
}

func encodePendingLine(raw []byte, hmacKey, projID, domain string, hmacRequired bool) (string, error) {
	if !hmacRequired {
		return string(raw), nil
	}
	mac, merr := workspace.ComputeHMAC(hmacKey, domain, projID, raw)
	if merr != nil {
		return "", merr
	}
	wrapped, werr := json.Marshal(signedPendingEventLine{
		V:   1,
		MAC: mac,
		Raw: json.RawMessage(raw),
	})
	if werr != nil {
		return "", werr
	}
	return string(wrapped), nil
}

// QueueEvent appends a sanitized EventV2 line to <stateDir>/pending-events.jsonl (max 1,000 lines; zero raw prompts or secrets).
// In project mode (.brain/.local/), every line is HMAC-SHA256 authenticated using the machine-local key in trusted.json.
func QueueEvent(stateDir string, ev schema.EventV2) error {
	return QueueEventContext(context.Background(), stateDir, ev)
}

// Hooks must remain silent. Count an unconfirmed publication only when
// telemetry is already available, with no event data or new time budget.
func queueHookEvent(ctx context.Context, stateDir string, ev schema.EventV2) {
	err := QueueEventContext(ctx, stateDir, ev)
	if err == nil || ctx.Err() != nil || errors.Is(err, workspace.ErrUntrustedState) {
		return
	}
	if fi, err := os.Lstat(filepath.Join(stateDir, "usage.sqlite3")); err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if u, err := telemetry.OpenContext(ctx, stateDir); err == nil {
		_ = u.RecordQueueUnconfirmed(ctx)
		_ = u.Close()
	}
}

type pendingWrite struct {
	ctx    context.Context
	raw    []byte
	result chan error
}

type pendingGroupKey struct {
	dir   string
	trust *workspace.HookTrustContext
}

// A writer waiting for the file lock can publish other ready events from
// this process in the same atomic rename. Never share batches across roots.
var pendingWriters = struct {
	sync.Mutex
	groups map[pendingGroupKey][]pendingWrite
}{groups: make(map[pendingGroupKey][]pendingWrite)}

// QueueEventContext is like QueueEvent and reuses any immutable per-hook HookTrustContext on ctx.
func QueueEventContext(ctx context.Context, stateDir string, ev schema.EventV2) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(stateDir) == "" {
		return errors.New("stateDir must not be empty")
	}
	ev.SchemaVersion, ev.Prompt = schema.SchemaVersion, ""
	if clean, blk, _ := security.SanitizeText(ev.Command); blk {
		ev.Command = ""
	} else {
		ev.Command = clean
	}
	if clean, blk, _ := security.SanitizeText(ev.TestID); blk {
		ev.TestID = ""
	} else {
		ev.TestID = clean
	}
	if clean, blk, _ := security.SanitizeText(ev.ErrorSummary); blk {
		ev.ErrorSummary = ""
	} else {
		ev.ErrorSummary = truncateStringRunes(strings.Join(strings.Fields(clean), " "), 140)
	}
	if clean, blk, _ := security.SanitizeText(ev.RuleText); blk {
		ev.RuleText = ""
	} else {
		ev.RuleText = truncateStringRunes(strings.Join(strings.Fields(clean), " "), 240)
	}
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req := pendingWrite{ctx, raw, make(chan error, 1)}
	key := pendingGroupKey{stateDir, workspace.HookTrustFromContext(ctx)}
	pendingWriters.Lock()
	group := pendingWriters.groups[key]
	pendingWriters.groups[key] = append(group, req)
	pendingWriters.Unlock()
	if len(group) == 0 {
		// Resolve once per group, outside the file lock. The key never enters
		// shared state and every event still receives its own signature.
		secret, id, required, writeErr := workspace.ProjectHMACKeyContext(ctx, stateDir, "")
		var unlock func()
		var handedOff bool
		var until time.Time
		if writeErr == nil {
			wait := pendingWait
			if deadline, ok := ctx.Deadline(); ok {
				wait = min(wait, time.Until(deadline)-25*time.Millisecond)
			}
			if wait <= 0 {
				writeErr = context.DeadlineExceeded
			} else {
				until = time.Now().Add(wait)
				unlock, handedOff, writeErr = acquirePendingWriter(stateDir, req, until, secret, id, required)
			}
		}
		pendingWriters.Lock()
		batch := pendingWriters.groups[key]
		delete(pendingWriters.groups, key)
		pendingWriters.Unlock()
		if handedOff {
			req.result <- nil
			batch = batch[1:]
			if len(batch) != 0 {
				unlock, writeErr = workspace.AcquireLock(filepath.Join(stateDir, "pending-events.lock"), time.Until(until))
			}
		}
		if unlock != nil {
			writeErr = appendPendingBatch(stateDir, batch, secret, id, required)
			unlock()
		}
		for _, w := range batch {
			if w.result != nil {
				w.result <- writeErr
			}
		}
	}
	return <-req.result
}

func checkPendingState(stateDir string) error {
	migrated, merr := isMigratedLegacyExternalStateDir(stateDir)
	if merr != nil {
		return merr
	}
	if migrated {
		return fmt.Errorf("%w: legacy external state directory migrated to project mode", workspace.ErrUntrustedState)
	}
	return nil
}

func appendPendingBatch(stateDir string, batch []pendingWrite, secret, id string, required bool) error {
	// Recheck migration under lock even if the writer already checked before staging.
	if err := checkPendingState(stateDir); err != nil {
		return err
	}
	qPath := filepath.Join(stateDir, PendingEventsFile)
	lines, rerr := readNonEmptyLinesStrict(qPath)
	if rerr != nil {
		return fmt.Errorf("read pending queue: %w", rerr)
	}
	start := len(lines)
	for i, w := range batch {
		if err := w.ctx.Err(); err != nil {
			w.result <- err
			batch[i].result = nil
			continue
		}
		line, err := formatPendingEventLine(w.raw, secret, id, required)
		if err != nil {
			return err
		}
		lines = append(lines, line)
	}
	if len(lines) == start {
		return nil
	}
	claims := claimPendingOffers(stateDir, secret, id, required)
	for _, c := range claims {
		lines = append(lines, c.line)
	}
	if len(lines) > MaxPendingEvents {
		lines = lines[len(lines)-MaxPendingEvents:]
	}
	if err := workspace.WriteFileAtomicNoSync(qPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	for _, c := range claims {
		_ = os.Rename(c.base+".claim", c.ack)
	}
	return nil
}

// DrainPendingEvents reads and clears queued events from <stateDir>/pending-events.jsonl.
func DrainPendingEvents(stateDir string) ([]schema.EventV2, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("stateDir must not be empty")
	}
	unlock, err := workspace.AcquireLock(filepath.Join(stateDir, "pending-events.lock"), 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer unlock()
	qPath := filepath.Join(stateDir, PendingEventsFile)
	lines, rerr := readNonEmptyLinesStrict(qPath)
	if rerr != nil {
		return nil, fmt.Errorf("read pending queue: %w", rerr)
	}
	if len(lines) == 0 {
		_ = os.Remove(qPath)
		return nil, nil
	}
	events, _, _, _, perr := parseEventLinesAuthenticated(stateDir, lines)
	if perr != nil {
		return nil, perr
	}
	_ = os.Remove(qPath)
	return events, nil
}

// MigratePendingEvents validates legacy external pending-events.jsonl lines and writes them
// HMAC-signed into dstStateDir. Corrupt/unparseable lines are skipped cleanly.
func MigratePendingEvents(srcStateDir, dstStateDir, hmacKey, projectID string) error {
	srcPath := filepath.Join(filepath.Clean(srcStateDir), PendingEventsFile)
	lines, err := readNonEmptyLinesStrict(srcPath)
	if err != nil || len(lines) == 0 {
		return err
	}
	var out []string
	for _, l := range lines {
		var rawEv []byte
		var env signedPendingEventLine
		if json.Unmarshal([]byte(l), &env) == nil && env.V == 1 && len(env.Raw) > 0 {
			rawEv = env.Raw
		} else {
			rawEv = []byte(l)
		}
		var ev schema.EventV2
		if json.Unmarshal(rawEv, &ev) != nil {
			continue
		}
		ev.Prompt = ""
		canonRaw, merr := json.Marshal(ev)
		if merr != nil {
			continue
		}
		mac, herr := workspace.ComputeHMAC(hmacKey, pendingEventHMACDomain, projectID, canonRaw)
		if herr != nil {
			return herr
		}
		wrapped, werr := json.Marshal(signedPendingEventLine{V: 1, MAC: mac, Raw: json.RawMessage(canonRaw)})
		if werr != nil {
			continue
		}
		out = append(out, string(wrapped))
	}
	if len(out) == 0 {
		return nil
	}
	if len(out) > MaxPendingEvents {
		out = out[len(out)-MaxPendingEvents:]
	}
	return workspace.WriteFileAtomic(filepath.Join(filepath.Clean(dstStateDir), PendingEventsFile), []byte(strings.Join(out, "\n")+"\n"), 0o600)
}

// SyncOpts configures workspace synchronization behavior.
type SyncOpts struct {
	Full        bool
	Incremental bool // When true (Stop-hook --bg), sync only drained ChangedPaths + MemoryWritten if a recent full sync exists.
	Paths       []string
}

// SyncWorkspace updates the Layer 0 index; when full or no explicit paths are provided,
// it runs Layer 1 autonomy + index sync FIRST and commits queue removal only after both succeed.
func SyncWorkspace(ctx context.Context, projectRoot string, full bool, paths []string) (SyncReport, error) {
	return SyncWorkspaceWithOpts(ctx, projectRoot, SyncOpts{Full: full, Paths: paths})
}

// SyncWorkspaceWithOpts executes Layer 1 autonomy + Layer 0 index sync with optional Stop-hook incremental mode.
func SyncWorkspaceWithOpts(ctx context.Context, projectRoot string, opts SyncOpts) (SyncReport, error) {
	canonRoot, err := workspace.ResolveRoot(projectRoot)
	if err != nil {
		return SyncReport{}, err
	}
	cfg, err := schema.LoadConfig(canonRoot)
	if err != nil {
		return SyncReport{}, err
	}
	ps, err := workspace.ResolveProjectState(canonRoot, cfg.StateDir, cfg.StateMode, workspace.ResolveStateOpts{Create: false})
	if err != nil {
		return SyncReport{}, err
	}
	// Shared safe bootstrap for linked Git worktrees inheriting trust from a trusted main repository.
	if ps.Mode == workspace.StateModeProject {
		if berr := bootstrapWorktreeIfNeeded(ctx, canonRoot, ps); berr != nil {
			return SyncReport{}, berr
		}
	}
	// Never create .brain/.local/, external state dirs, or lock files for an uninitialized/untrusted repo.
	if !workspace.IsTrusted(ps.StateDir, canonRoot) {
		return SyncReport{}, fmt.Errorf("%w: project is not initialized; run 'kn init' first", workspace.ErrUntrustedState)
	}
	if ps.Mode != workspace.StateModeProject {
		if mkErr := os.MkdirAll(ps.StateDir, 0o700); mkErr != nil {
			return SyncReport{}, fmt.Errorf("create state dir: %w", mkErr)
		}
	}
	stateDir := ps.StateDir
	var rep SyncReport
	if !opts.Incremental && len(opts.Paths) == 0 {
		if err := consistency.FinishPendingWikiCommit(canonRoot, stateDir, ps.MetaDir); err != nil {
			return rep, err
		}
	}
	var events []schema.EventV2
	var consumedLines []string
	processQueue := opts.Full || len(opts.Paths) == 0
	var procErr error
	if processQueue {
		unlockQueue, qerr := workspace.AcquireLock(filepath.Join(stateDir, "queue-process.lock"), 5*time.Second)
		if qerr != nil {
			return rep, qerr
		}
		defer unlockQueue()
		events, consumedLines, err = peekPendingEvents(stateDir)
		if err != nil {
			return rep, err
		}
		rep.EventsProcessed = len(events)
		if len(events) > 0 && !cfg.Off {
			proc, perr := memory.ProcessSessionEvents(canonRoot, stateDir, events, cfg)
			rep.MemoryWritten = proc.Written
			if perr != nil {
				// Never block index freshness sync on an autonomous memory journal error:
				// preserve pending-events.jsonl unconsumed, still refresh index.sqlite3 below
				// via full mtime-incremental sync, and surface procErr afterwards.
				procErr = perr
			}
		}
	}
	st, err := index.Open(stateDir, canonRoot)
	if err != nil {
		return rep, errors.Join(err, procErr)
	}
	switch {
	case len(opts.Paths) > 0 && !opts.Full:
		rep.IndexStats, err = st.SyncPaths(ctx, canonRoot, opts.Paths)
	default:
		// Stop receives a partial event stream. Walk once to discover new,
		// deleted or renamed files while skipping unchanged content.
		rep.IndexStats, err = st.Sync(ctx, canonRoot, opts.Full)
	}
	closeErr := st.Close()
	if err != nil || closeErr != nil {
		return rep, errors.Join(err, closeErr, procErr)
	}
	if procErr != nil {
		return rep, procErr
	}
	if processQueue && len(consumedLines) > 0 {
		if cerr := commitPendingEvents(stateDir, consumedLines, openUnmatchedFails(events)); cerr != nil {
			return rep, fmt.Errorf("commit pending events: %w", cerr)
		}
	}
	// Out-of-band 90-day telemetry retention so usage.sqlite3 never grows unbounded (zero hook hot-path cost).
	if u, uerr := telemetry.Open(stateDir); uerr == nil {
		_, _ = u.PruneOldSessions(ctx, 90*24*time.Hour)
		_ = u.Close()
	}
	// Safe 7-day / 2-observation silent registry pruning on foreground syncs (never hot hook path).
	if !opts.Incremental {
		_, _ = workspace.PruneTrustedRegistrySilent(cfg.StateDir, time.Now().UTC())
	}
	return rep, nil
}

func peekPendingEvents(stateDir string) ([]schema.EventV2, []string, error) {
	unlock, err := workspace.AcquireLock(filepath.Join(stateDir, "pending-events.lock"), 2*time.Second)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	scanPendingOffers(stateDir, false)
	lines, rerr := readNonEmptyLinesStrict(filepath.Join(stateDir, PendingEventsFile))
	if rerr != nil {
		return nil, nil, fmt.Errorf("read pending queue: %w", rerr)
	}
	events, validLines, corruptLines, droppedLines, perr := parseEventLinesAuthenticated(stateDir, lines)
	if perr != nil {
		return nil, nil, perr
	}
	if len(corruptLines) > 0 {
		// Preserve corrupt JSONL lines in a quarantine sidecar rather than silently consuming/dropping them.
		qName := fmt.Sprintf("pending-events.corrupt-%d.jsonl", time.Now().UTC().UnixNano())
		if qerr := workspace.WriteFileAtomic(filepath.Join(stateDir, qName), []byte(strings.Join(corruptLines, "\n")+"\n"), 0o600); qerr != nil {
			return nil, nil, fmt.Errorf("quarantine corrupt pending events: %w", qerr)
		}
		// Only consume corrupt lines once durably quarantined.
		validLines = append(validLines, corruptLines...)
	}
	// Drop unauthenticated/tampered lines in project mode without executing or quarantining them.
	if len(droppedLines) > 0 {
		validLines = append(validLines, droppedLines...)
	}
	return events, validLines, nil
}

func commitPendingEvents(stateDir string, consumedLines []string, retain []schema.EventV2) error {
	unlock, err := workspace.AcquireLock(filepath.Join(stateDir, "pending-events.lock"), 2*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	qPath := filepath.Join(stateDir, PendingEventsFile)
	cur, rerr := readNonEmptyLinesStrict(qPath)
	if rerr != nil {
		return fmt.Errorf("read pending queue: %w", rerr)
	}
	toDrop := make(map[string]int, len(consumedLines))
	for _, line := range consumedLines {
		toDrop[line]++
	}
	var next []string
	if len(retain) > 0 {
		hmacKey, projID, hmacRequired, kerr := workspace.ProjectHMACKey(stateDir, "")
		if hmacRequired && kerr != nil {
			return fmt.Errorf("load hmac key for retained events: %w", kerr)
		}
		for _, ev := range retain {
			raw, merr := json.Marshal(ev)
			if merr != nil {
				continue
			}
			if !hmacRequired {
				next = append(next, string(raw))
				continue
			}
			mac, cerr := workspace.ComputeHMAC(hmacKey, pendingEventHMACDomain, projID, raw)
			if cerr != nil {
				continue
			}
			if wrapped, werr := json.Marshal(signedPendingEventLine{V: 1, MAC: mac, Raw: json.RawMessage(raw)}); werr == nil {
				next = append(next, string(wrapped))
			}
		}
	}
	for _, line := range cur {
		if toDrop[line] > 0 {
			toDrop[line]--
			continue
		}
		next = append(next, line)
	}
	if len(next) == 0 {
		if rerr := os.Remove(qPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("remove emptied pending queue: %w", rerr)
		}
		return nil
	}
	if len(next) > MaxPendingEvents {
		next = next[len(next)-MaxPendingEvents:]
	}
	return workspace.WriteFileAtomic(qPath, []byte(strings.Join(next, "\n")+"\n"), 0o600)
}

func openUnmatchedFails(events []schema.EventV2) []schema.EventV2 {
	type fk struct{ sess, cmd, cwd, tid string }
	type indexedEv struct {
		idx int
		ev  schema.EventV2
	}
	open := map[fk]indexedEv{}
	sessionEdits := map[string][]indexedEv{}
	hasOpenForSess := func(sess string) bool {
		for k := range open {
			if k.sess == sess {
				return true
			}
		}
		return false
	}
	for i, ev := range events {
		sess := firstNonEmpty(ev.SessionID, "default")
		if len(ev.ChangedPaths) > 0 && hasOpenForSess(sess) {
			sessionEdits[sess] = append(sessionEdits[sess], indexedEv{idx: i, ev: ev})
		}
		cmd, cwd, tid := strings.TrimSpace(ev.Command), strings.TrimSpace(ev.Cwd), strings.TrimSpace(ev.TestID)
		if cmd == "" || cwd == "" || tid == "" {
			continue
		}
		k := fk{sess, cmd, cwd, tid}
		st := strings.ToLower(strings.TrimSpace(ev.TestStatus))
		if st == "fail" || (ev.ExitCode != 0 && st != "pass") {
			open[k] = indexedEv{idx: i, ev: ev}
		} else if st == "pass" && ev.ExitCode == 0 {
			delete(open, k)
			if tid == cmd {
				for okKey := range open {
					if okKey.sess == k.sess && okKey.cmd == k.cmd && okKey.cwd == k.cwd {
						delete(open, okKey)
					}
				}
			}
			if !hasOpenForSess(sess) {
				delete(sessionEdits, sess)
			}
		}
	}
	if len(open) == 0 {
		return nil
	}
	retainByIdx := map[int]schema.EventV2{}
	openSess := map[string]bool{}
	for k, item := range open {
		retainByIdx[item.idx] = item.ev
		openSess[k.sess] = true
	}
	for sess, edits := range sessionEdits {
		if !openSess[sess] {
			continue
		}
		for _, item := range edits {
			retainByIdx[item.idx] = item.ev
		}
	}
	var out []schema.EventV2
	for i := range events {
		if ev, ok := retainByIdx[i]; ok {
			out = append(out, ev)
		}
	}
	return out
}

func readNonEmptyLinesStrict(p string) ([]string, error) {
	if lfi, lerr := os.Lstat(p); lerr == nil {
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: pending queue %q must be a regular non-symlink file", workspace.ErrUntrustedState, p)
		}
	} else if errors.Is(lerr, os.ErrNotExist) {
		return nil, nil
	} else {
		return nil, lerr
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if t := strings.TrimSpace(l); t != "" {
			lines = append(lines, t)
		}
	}
	return lines, nil
}

func readNonEmptyLines(p string) []string {
	lines, _ := readNonEmptyLinesStrict(p)
	return lines
}

func parseEventLines(lines []string) []schema.EventV2 {
	events, _, _ := parseEventLinesSplit(lines)
	return events
}

func parseEventLinesAuthenticated(stateDir string, lines []string) (events []schema.EventV2, validLines []string, corruptLines []string, droppedUntrusted []string, err error) {
	hmacKey, projID, hmacRequired, kerr := workspace.ProjectHMACKey(stateDir, "")
	if hmacRequired && kerr != nil {
		return nil, nil, nil, nil, kerr
	}
	for _, l := range lines {
		var env signedPendingEventLine
		if json.Unmarshal([]byte(l), &env) == nil && env.V == 1 && len(env.Raw) > 0 {
			if hmacRequired && !workspace.VerifyHMAC(hmacKey, pendingEventHMACDomain, projID, env.Raw, env.MAC) {
				droppedUntrusted = append(droppedUntrusted, l)
				continue
			}
			var ev schema.EventV2
			if json.Unmarshal(env.Raw, &ev) == nil {
				events = append(events, ev)
				validLines = append(validLines, l)
			} else if hmacRequired {
				droppedUntrusted = append(droppedUntrusted, l)
			} else {
				corruptLines = append(corruptLines, l)
			}
			continue
		}
		if hmacRequired {
			// Unsigned or malformed line in in-repo project mode: drop without executing.
			droppedUntrusted = append(droppedUntrusted, l)
			continue
		}
		var ev schema.EventV2
		if json.Unmarshal([]byte(l), &ev) == nil {
			events = append(events, ev)
			validLines = append(validLines, l)
		} else {
			corruptLines = append(corruptLines, l)
		}
	}
	return events, validLines, corruptLines, droppedUntrusted, nil
}

func parseEventLinesSplit(lines []string) (events []schema.EventV2, validLines []string, corruptLines []string) {
	for _, l := range lines {
		var ev schema.EventV2
		if json.Unmarshal([]byte(l), &ev) == nil {
			events = append(events, ev)
			validLines = append(validLines, l)
		} else {
			corruptLines = append(corruptLines, l)
		}
	}
	return events, validLines, corruptLines
}

// verifyMainRepoDirectTrustForBootstrap checks that mainRoot holds an active, non-revoked,
// non-inherited trusted.json entry with a non-empty DirID matching live disk identity.
func verifyMainRepoDirectTrustForBootstrap(stateBase, mainRoot string) (workspace.TrustedProject, bool, error) {
	mainEntry, mainOK, merr := workspace.LookupTrustedEntry(stateBase, mainRoot)
	if merr != nil {
		return workspace.TrustedProject{}, false, fmt.Errorf("read machine trust registry for main repo: %w", merr)
	}
	if !mainOK || mainEntry.Revoked || mainEntry.InheritedFrom != "" {
		return workspace.TrustedProject{}, false, nil
	}
	if strings.TrimSpace(mainEntry.DirID) == "" {
		return workspace.TrustedProject{}, false, nil
	}
	liveMainID, idErr := workspace.FileIdentity(mainRoot)
	if idErr != nil {
		return workspace.TrustedProject{}, false, fmt.Errorf("read main repository identity: %w", idErr)
	}
	if liveMainID == "" || liveMainID != mainEntry.DirID {
		return workspace.TrustedProject{}, false, nil
	}
	return mainEntry, true, nil
}

// bootstrapWorktreeIfNeeded initializes a linked Git worktree's in-repo .brain/.local/ state
// safely under lifecycle.lock when the worktree inherits trust from an already-trusted main repo
// but does not yet have its own bound trusted.json entry. Inherited trust stays tethered via
// inherited_from (never promoted to permanent independent trust without explicit `kn init`).
func bootstrapWorktreeIfNeeded(ctx context.Context, canonRoot string, ps workspace.ProjectState) error {
	if ps.Mode != workspace.StateModeProject {
		return nil
	}
	entry, ok, err := workspace.LookupTrustedEntry(ps.StateBase, canonRoot)
	if err != nil {
		return fmt.Errorf("read machine trust registry: %w", err)
	}
	if ok {
		if entry.Revoked {
			return fmt.Errorf("%w: worktree trust is revoked", workspace.ErrUntrustedState)
		}
		if entry.DBFileID != "" {
			return nil
		}
	}
	// Only linked Git worktrees inheriting verified non-revoked trust from a trusted main repo may
	// auto-bootstrap. Validate main-repo trust and live DirID BEFORE creating any lifecycle lock.
	_, mainRoot, isWT, okWT := workspace.ResolveVerifiedGitCommonDir(canonRoot)
	if !okWT || !isWT {
		return nil
	}
	if workspace.IsWorktreeRevoked(ps.StateDir, canonRoot) {
		return fmt.Errorf("%w: worktree trust is revoked", workspace.ErrUntrustedState)
	}
	if _, mainTrusted, merr := verifyMainRepoDirectTrustForBootstrap(ps.StateBase, mainRoot); merr != nil {
		return merr
	} else if !mainTrusted {
		return nil
	}
	preWTDirID, idErr := workspace.FileIdentity(canonRoot)
	if idErr != nil {
		return fmt.Errorf("read worktree root identity: %w", idErr)
	}
	if preWTDirID == "" {
		return fmt.Errorf("%w: empty worktree root identity", workspace.ErrUntrustedState)
	}

	unlockLife, lerr := workspace.AcquireProjectLifecycleLock(ps.StateDir, canonRoot)
	if lerr != nil {
		return fmt.Errorf("acquire worktree bootstrap lock: %w", lerr)
	}
	defer unlockLife()

	// Re-verify ALL trust and OS directory identities inside lifecycle.lock before mutating disk.
	if workspace.IsWorktreeRevoked(ps.StateDir, canonRoot) {
		return fmt.Errorf("%w: worktree trust is revoked", workspace.ErrUntrustedState)
	}
	entry, ok, err = workspace.LookupTrustedEntry(ps.StateBase, canonRoot)
	if err != nil {
		return fmt.Errorf("read machine trust registry: %w", err)
	}
	if ok {
		if entry.Revoked {
			return fmt.Errorf("%w: worktree trust is revoked", workspace.ErrUntrustedState)
		}
		if entry.DBFileID != "" {
			return nil
		}
	}
	mainEntry, mainTrusted, merr := verifyMainRepoDirectTrustForBootstrap(ps.StateBase, mainRoot)
	if merr != nil {
		return merr
	}
	if !mainTrusted {
		return fmt.Errorf("%w: main repository is no longer directly trusted", workspace.ErrUntrustedState)
	}
	postWTDirID, idErr := workspace.FileIdentity(canonRoot)
	if idErr != nil {
		return fmt.Errorf("read worktree root identity: %w", idErr)
	}
	if postWTDirID == "" || postWTDirID != preWTDirID {
		return fmt.Errorf("%w: worktree root directory identity changed while acquiring lock", workspace.ErrUntrustedState)
	}

	localDir, err := workspace.EnsureProjectLocalDir(canonRoot, ps.BrainDir)
	if err != nil {
		return err
	}
	// Remove ONLY known unbound regular/symlink runtime files (never directories, user files, or
	// .brain/memory/) so a malicious branch checked out into a worktree cannot smuggle a SQLite DB.
	if cerr := clearKnownUntrustedRuntimeFiles(localDir); cerr != nil {
		return cerr
	}

	st, err := index.OpenForInit(localDir, canonRoot)
	if err != nil {
		return err
	}
	_, syncErr := st.Sync(ctx, canonRoot, false)
	closeErr := st.Close()
	if syncErr != nil {
		return errors.Join(syncErr, closeErr)
	}
	if closeErr != nil {
		return closeErr
	}
	u, uerr := telemetry.OpenForInit(localDir)
	if uerr != nil {
		return fmt.Errorf("init worktree usage store: %w", uerr)
	}
	if cerr := u.Close(); cerr != nil {
		return fmt.Errorf("close worktree usage store: %w", cerr)
	}
	_, err = workspace.WriteTrustedProject(workspace.WriteTrustedProjectParams{
		StateBase:     ps.StateBase,
		ProjectRoot:   canonRoot,
		StateMode:     workspace.StateModeProject,
		BrainDir:      ps.BrainDir,
		StateDir:      localDir,
		HookSources:   mainEntry.HookSources,
		InheritedFrom: mainEntry.ProjectID,
	})
	return err
}

func clearKnownUntrustedRuntimeFiles(localDir string) error {
	for _, name := range []string{
		"index.sqlite3", "index.sqlite3-wal", "index.sqlite3-shm", "index.sqlite3-journal",
		"usage.sqlite3", "usage.sqlite3-wal", "usage.sqlite3-shm", "usage.sqlite3-journal",
		PendingEventsFile, "auto-journal.json",
	} {
		p := filepath.Join(localDir, name)
		if err := removeFileRetry(p); err != nil {
			return fmt.Errorf("clear untrusted runtime file %s: %w", name, err)
		}
	}
	return nil
}

var triggerBgSyncTestHook func(projectRoot string)

// isMigratedLegacyExternalStateDir checks trusted.json unconditionally (ignoring any lingering
// legacy trust.json) and fails closed if trusted.json cannot be read, preventing late external
// queue writes into a projects/<id>/ directory that has already migrated to .brain/.local/.
func isMigratedLegacyExternalStateDir(stateDir string) (bool, error) {
	clean := filepath.Clean(strings.TrimSpace(stateDir))
	parent := filepath.Dir(clean)
	if !strings.EqualFold(filepath.Base(parent), "projects") {
		return false, nil
	}
	base := filepath.Dir(parent)
	pid := filepath.Base(clean)
	reg, exists, err := workspace.LoadTrustedRegistry(base)
	if err != nil {
		return false, fmt.Errorf("%w: cannot verify legacy migration state: %v", workspace.ErrUntrustedState, err)
	}
	if !exists {
		return false, nil
	}
	e, ok := reg.Projects[pid]
	return ok && !e.Revoked && e.StateMode == string(workspace.StateModeProject), nil
}

func triggerBgSync(projectRoot string) {
	if triggerBgSyncTestHook != nil {
		triggerBgSyncTestHook(projectRoot)
		return
	}
	bin, _ := resolveExecutable()
	_ = spawnBgSync(firstNonEmpty(bin, "kn"), projectRoot)
}

func writeHookAdditionalContext(w io.Writer, eventName, text string) error {
	if w == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	b, err := json.Marshal(map[string]any{
		"hookSpecificOutput": map[string]string{"hookEventName": eventName, "additionalContext": text},
	})
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func extractRootHint(raw []byte) string {
	hint, _, _, _ := extractRootHintForHarness("", raw)
	return hint
}

func extractRootHintForHarness(_ string, raw []byte) (hint, declaredWS string, hasHint, ambiguous bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", "", false, false
	}
	var h struct {
		Cwd            string   `json:"cwd"`
		WorkspacePath  string   `json:"workspacePath"`
		WorkspacePaths []string `json:"workspacePaths"`
	}
	// Fail closed on malformed JSON or wrong-typed root fields (e.g. "workspacePath": 123).
	if err := json.Unmarshal(raw, &h); err != nil {
		return "", "", true, true
	}
	cwd := strings.TrimSpace(h.Cwd)
	ws := strings.TrimSpace(h.WorkspacePath)
	var wsList []string
	for _, p := range h.WorkspacePaths {
		if t := strings.TrimSpace(p); t != "" {
			wsList = append(wsList, t)
		}
	}

	// Reconcile ALL declared workspacePath, workspacePaths, and cwd fields uniformly across all harnesses.
	var wsCanon string
	if ws != "" {
		var werr error
		wsCanon, werr = workspace.ResolveRoot(ws)
		if werr != nil {
			return "", "", true, true
		}
	}
	var wsCanonList []string
	for _, w := range wsList {
		wc, werr := workspace.ResolveRoot(w)
		if werr != nil {
			return "", "", true, true
		}
		dup := false
		for _, ex := range wsCanonList {
			if workspace.SameCanonicalRoot(ex, wc) {
				dup = true
				break
			}
		}
		if !dup {
			wsCanonList = append(wsCanonList, wc)
		}
	}
	if wsCanon != "" && len(wsCanonList) > 0 {
		found := false
		for _, wc := range wsCanonList {
			if workspace.SameCanonicalRoot(wsCanon, wc) {
				found = true
				break
			}
		}
		if !found {
			return "", "", true, true
		}
	}

	if cwd != "" {
		cwdCanon, cerr := workspace.ResolveRoot(cwd)
		if cerr != nil {
			return "", "", true, true
		}
		if wsCanon != "" && !pathWithinRoot(wsCanon, cwdCanon) {
			return "", "", true, true
		}
		matchedWS := wsCanon
		if len(wsCanonList) > 0 {
			matched := 0
			for _, wc := range wsCanonList {
				if pathWithinRoot(wc, cwdCanon) {
					matched++
					matchedWS = wc
				}
			}
			if matched != 1 {
				return "", "", true, true
			}
		}
		return cwd, matchedWS, true, false
	}
	if len(wsCanonList) > 1 {
		return "", "", true, true
	}
	if len(wsCanonList) == 1 {
		return wsList[0], wsCanonList[0], true, false
	}
	if ws != "" {
		return ws, wsCanon, true, false
	}
	return "", "", false, false
}

func pathWithinRoot(canonRoot, target string) bool {
	rel, err := filepath.Rel(canonRoot, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func resolveEventCwd(canonRoot, rawCwd string) string {
	if strings.TrimSpace(rawCwd) == "" {
		return canonRoot
	}
	c, err := workspace.ResolveRoot(rawCwd)
	if err != nil {
		return canonRoot
	}
	if pathWithinRoot(canonRoot, c) {
		return c
	}
	return canonRoot
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func normEventName(s string) string {
	return strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.TrimSpace(s)))
}

func promptHash(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }

func isWriteTool(toolName string) bool {
	return writeTools[strings.ToLower(strings.TrimSpace(toolName))]
}

func extractToolInputField(raw json.RawMessage, keys ...string) string {
	var m map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractToolInputPathField(raw json.RawMessage, keys ...string) string {
	var m map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.Trim(v, "\r\n")
		}
	}
	return ""
}

func extractMultiEditPaths(raw json.RawMessage) []string {
	var m map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	edits, ok := m["edits"].([]any)
	if !ok || len(edits) == 0 {
		return nil
	}
	var out []string
	for _, it := range edits {
		em, ok := it.(map[string]any)
		if !ok {
			continue
		}
		for _, k := range []string{"file_path", "path", "notebook_path"} {
			if v, ok := em[k].(string); ok && strings.TrimSpace(v) != "" {
				out = append(out, strings.Trim(v, "\r\n"))
				break
			}
		}
	}
	return out
}

func extractApplyPatchPaths(toolName string, raw json.RawMessage) []string {
	tool := strings.ToLower(strings.TrimSpace(toolName))
	if len(raw) == 0 || (tool != "apply_patch" && tool != "patch") {
		return nil
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		// Codex uses command for both Bash and apply_patch. Only the latter
		// carries a patch, and the body must never become a queued command.
		if tool == "apply_patch" {
			text = extractToolInputField(raw, "command")
		}
		if text != "" {
			text = strings.ReplaceAll(text, "\r\n", "\n")
			if !strings.HasPrefix(text, "*** Begin Patch\n") || !strings.HasSuffix(text, "\n*** End Patch") {
				return nil
			}
		} else {
			text = extractToolInputField(raw, "patch", "input", "diff", "content")
		}
	}
	if text == "" {
		return nil
	}
	initProtocolRegexes()
	var out []string
	for _, m := range applyPatchPathRe.FindAllStringSubmatch(text, -1) {
		if len(m) > 1 && strings.TrimSpace(m[1]) != "" {
			out = append(out, strings.Trim(m[1], "\r\n"))
		}
	}
	return out
}

// toolObject keeps JSON types intact. The hook envelope has already passed
// json.Unmarshal, but a duplicate key must not hide a conflicting signal.
func toolObject(raw json.RawMessage) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	fields := make(map[string]any)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return nil
		}
		if _, duplicate := fields[name]; duplicate {
			return nil
		}
		var value any
		if dec.Decode(&value) != nil {
			return nil
		}
		fields[name] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil
	}
	return fields
}

// A timeout requested in tool_input is a limit. Timeout metadata in a
// response, and any indication of asynchronous execution, preclude capture.
func foregroundTool(fields map[string]any, input bool) bool {
	for key, v := range fields {
		k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
		switch k {
		case "runinbackground", "background", "isbackground", "async", "isasync",
			"interrupted", "isinterrupt", "isinterrupted", "cancelled", "canceled", "isimage":
			if v != false {
				return false
			}
		case "timeout":
			if _, numeric := v.(json.Number); !input || !numeric {
				return false
			}
		default:
			if strings.Contains(k, "background") || strings.Contains(k, "timeout") || strings.Contains(k, "timedout") {
				return false
			}
		}
	}
	return fields != nil
}

// Merge only structured status fields from the envelope and response. A
// string, null or contradictory code cannot establish a completed test.
type toolStatus struct {
	code    *int
	errText string
	failed  bool
}

func (s *toolStatus) read(fields map[string]any) bool {
	if !foregroundTool(fields, false) {
		return false
	}
	for key, v := range fields {
		switch key {
		case "exit_code", "exitCode", "code":
			n, ok := v.(json.Number)
			code, err := strconv.Atoi(string(n))
			if !ok || err != nil || (s.code != nil && *s.code != code) {
				return false
			}
			s.code = &code
		case "error":
			msg, ok := v.(string)
			if !ok {
				return false
			}
			s.errText = firstNonEmpty(s.errText, msg)
		case "isError", "is_error", "failed":
			flag, ok := v.(bool)
			if !ok {
				return false
			}
			s.failed = s.failed || flag
		case "success", "ok":
			flag, ok := v.(bool)
			if !ok {
				return false
			}
			s.failed = s.failed || !flag
		case "status":
			// Status labels alone never establish completion.
			switch v {
			case "ok", "passed", "success":
			case "failed", "failure", "error":
				s.failed = true
			default:
				return false
			}
		}
	}
	return true
}

func (s toolStatus) clean() bool {
	return !s.failed && s.errText == "" && (s.code == nil || *s.code == 0)
}

// Only a failure event, an explicit error or a nonzero code can get here.
// Legacy adapters may omit the numeric code even on a definite failure.
func (s toolStatus) failureCode() (int, bool) {
	if s.code == nil && s.errText == "" && !s.failed {
		return 0, false
	}
	code := 1
	if s.code != nil {
		code = *s.code
	}
	if n, ok := parseExitCodeFromText(s.errText); ok {
		if s.code != nil && code != n {
			return 0, false
		}
		code = n
	}
	return code, code != 0 && !strings.Contains(strings.ToLower(s.errText), "command timed out")
}

// Match the command being run, not a mention of a test in a script, patch,
// argument or pipeline. No shell parsing or execution takes place here.
func foregroundTestCommand(input json.RawMessage, fallback string, keys ...string) string {
	cmd := strings.TrimSpace(fallback)
	if len(input) != 0 {
		fields := toolObject(input)
		if !foregroundTool(fields, true) {
			return ""
		}
		for _, key := range keys {
			if v, present := fields[key]; present {
				value, ok := v.(string)
				value = strings.TrimSpace(value)
				if !ok || value == "" || (cmd != "" && cmd != value) {
					return ""
				}
				cmd = value
			}
		}
	}
	if !isTestCommand(cmd) || noTestRunRe.MatchString(cmd) || strings.ContainsAny(cmd, "|;&<>\r\n\x00\x60$(){}#") {
		return ""
	}
	return cmd
}

// Output may contradict a structured success, but never proves one.
func cleanTestOutput(fields map[string]any) bool {
	initProtocolRegexes()
	for _, key := range []string{"stdout", "stderr", "output"} {
		v, present := fields[key]
		if !present {
			continue
		}
		text, ok := v.(string)
		if !ok || (key == "stderr" && strings.TrimSpace(text) != "") {
			return false
		}
		for _, m := range exitCodeRe.FindAllStringSubmatch(text, -1) {
			if m[1] != "0" {
				return false
			}
		}
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "FAIL" || strings.HasPrefix(line, "FAIL\t") || strings.HasPrefix(line, "--- FAIL:") {
				return false
			}
		}
	}
	return true
}

func parseExitCodeFromText(s string) (int, bool) {
	initProtocolRegexes()
	m := exitCodeRe.FindStringSubmatch(s)
	if len(m) < 2 {
		return 0, false
	}
	v, err := strconv.Atoi(m[1])
	return v, err == nil
}

func toRelPath(canonRoot, rawPath string) string {
	return toRelPathFrom(canonRoot, canonRoot, rawPath)
}

// toRelPathFrom resolves rawPath against baseCwd (when rawPath is relative and baseCwd lies inside canonRoot)
// and returns a validated canonRoot-relative slash path, rejecting any traversal outside canonRoot.
func toRelPathFrom(canonRoot, baseCwd, rawPath string) string {
	p := strings.Trim(rawPath, "\r\n")
	if strings.TrimSpace(p) == "" {
		return ""
	}
	if !filepath.IsAbs(p) && strings.TrimSpace(baseCwd) != "" && !workspace.SameCanonicalRoot(canonRoot, baseCwd) {
		p = filepath.Join(baseCwd, p)
	}
	if filepath.IsAbs(p) {
		rel, err := filepath.Rel(canonRoot, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return ""
		}
		p = rel
	}
	p = filepath.ToSlash(filepath.Clean(p))
	if _, err := security.SafeJoin(canonRoot, p); err != nil {
		return ""
	}
	return p
}

func isTestCommand(cmd string) bool {
	initProtocolRegexes()
	return testCmdRe.MatchString(cmd)
}

func deriveTestID(cmd, errText string) string {
	initProtocolRegexes()
	if m := firstNonEmpty(testNameRe.FindString(cmd), testNameRe.FindString(errText)); m != "" {
		return m
	}
	if isTestCommand(cmd) {
		return strings.Join(strings.Fields(cmd), " ")
	}
	return ""
}

func queueRuleIfPresent(ctx context.Context, h hookCtx, harness, sessionID, turnID, cwd, prompt string) {
	if h.cfg.Off || !strings.EqualFold(strings.TrimSpace(h.cfg.Autonomy), "auto") || h.cfg.MaxAutoPerSession == 0 {
		return
	}
	ruleText := memory.ExtractRuleCandidate(prompt)
	if ruleText == "" {
		return
	}
	queueHookEvent(ctx, h.stateDir, schema.EventV2{
		EventType:   "user_rule_candidate",
		Harness:     harness,
		SessionID:   sessionID,
		TurnID:      strings.TrimSpace(turnID),
		MessageRole: "user",
		Cwd:         cwd,
		RuleText:    ruleText,
	})
}

func extractErrorSummary(errText string) string {
	for _, rawLine := range strings.Split(strings.ReplaceAll(errText, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		clean, blk, _ := security.SanitizeText(line)
		if blk || clean == "" {
			continue
		}
		return truncateStringRunes(strings.Join(strings.Fields(clean), " "), 140)
	}
	return ""
}

func truncateStringRunes(s string, maxLen int) string {
	if r := []rune(s); len(r) > maxLen {
		return strings.TrimSpace(string(r[:maxLen]))
	}
	return s
}
