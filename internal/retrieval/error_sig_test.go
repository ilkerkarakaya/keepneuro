package retrieval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ilkerkarakaya/keepneuro/internal/index"
	"github.com/ilkerkarakaya/keepneuro/internal/memory"
	"github.com/ilkerkarakaya/keepneuro/internal/schema"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestErrorSignaturePreservesStatusCodesUTF8AndTailPriority(t *testing.T) {
	k403 := index.ErrorSignatureAnchorKey("upstream gateway returned HTTP response status:403 forbidden")
	k404 := index.ErrorSignatureAnchorKey("upstream gateway returned HTTP response status:404 not found")
	if k403 == "" || k404 == "" || k403 == k404 {
		t.Fatalf("distinct HTTP status codes must not collapse: k403=%q k404=%q", k403, k404)
	}
	k403b := index.ErrorSignatureAnchorKey("upstream gateway returned HTTP response status:403")
	k404b := index.ErrorSignatureAnchorKey("upstream gateway returned HTTP response status:404")
	if k403b == "" || k404b == "" || k403b == k404b {
		t.Fatalf("status:403 and status:404 must produce distinct keys: k403b=%q k404b=%q", k403b, k404b)
	}
	if bad := index.ErrorSignatureAnchorKey("exit status 1"); bad != "" {
		t.Fatalf("generic exit status must return empty key, got %q", bad)
	}
	longTR := strings.Repeat("ödeme doğrulama hatası ", 15)
	normTR := index.NormalizeErrorSignature(longTR)
	if !utf8.ValidString(normTR) {
		t.Fatalf("normalized Turkish signature split UTF-8 rune: %q", normTR)
	}
	// Multi-line build log with root error at line 12 (beyond first 6 lines) MUST capture tail root error!
	var logLines []string
	for i := 0; i < 10; i++ {
		logLines = append(logLines, "compiling module worker_step_alpha_beta_gamma_delta")
	}
	tailErr := "panic: close of closed channel at /home/alice/work/pkg/worker.go:42"
	logLines = append(logLines, tailErr)
	keys := index.ErrorSignatureAnchorKeys(strings.Join(logLines, "\n"))
	wantTail := index.ErrorSignatureAnchorKey(tailErr)
	foundTail := false
	for _, k := range keys {
		if k == wantTail {
			foundTail = true
		}
	}
	if !foundTail {
		t.Fatalf("expected tail root error key %q in %v", wantTail, keys)
	}
}

func TestFailureDejaVuMatchesNormalizedErrorAcrossMachinesAndAddresses(t *testing.T) {
	root := testutil.TempDir(t)
	stateDir := testutil.TempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "worker.go"), []byte("package pkg\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	evs, err := memory.ValidateEvidencePaths(root, []string{"pkg/worker.go"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memory.WriteRecord(root, schema.MemoryRecordV2{
		Kind:     "solved",
		ID:       "sol-nil-deref-worker",
		Title:    "Guard nil channel before closing worker",
		Status:   "active",
		Evidence: evs,
		ErrorSignatures: []string{
			"2026-01-10T08:15:22Z panic: close of closed channel at /home/alice/work/pkg/worker.go:42 (0xc00012a400)",
		},
	}, "Check closed atomic flag before closing done channel in pkg/worker.go."); err != nil {
		t.Fatal(err)
	}

	st, err := index.Open(stateDir, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.Sync(context.Background(), root, false); err != nil {
		t.Fatal(err)
	}

	// Verify normalized signature matches across OS paths (including Windows forward slashes C:/...), line numbers, timestamps, and hex addresses.
	k1 := index.ErrorSignatureAnchorKey("2026-01-10T08:15:22Z panic: close of closed channel at /home/alice/work/pkg/worker.go:42 (0xc00012a400)")
	k2 := index.ErrorSignatureAnchorKey("2026-12-06T15:40:01Z panic: close of closed channel at C:\\Users\\bob\\repo\\pkg\\worker.go:199 (0xc00099ff88)")
	k3 := index.ErrorSignatureAnchorKey("2026-12-06T15:40:01Z panic: close of closed channel at C:/Users/bob/repo/pkg/worker.go:205 (0xc000112233)")
	if k1 == "" || k1 != k2 || k1 != k3 {
		t.Fatalf("expected identical normalized error anchor key across Unix, Windows backslash, and Windows slash paths, got k1=%q k2=%q k3=%q", k1, k2, k3)
	}
	if bad := index.ErrorSignatureAnchorKey("exit 1"); bad != "" {
		t.Fatalf("generic short error must not generate anchor key, got %q", bad)
	}

	// Query in SolvedOnly mode with the different machine's error output -> MUST match sol-nil-deref-worker!
	res, err := Search(context.Background(), st, SearchOpts{
		Query:           "2026-12-06T15:40:01Z panic: close of closed channel at C:\\Users\\bob\\repo\\pkg\\worker.go:199 (0xc00099ff88)",
		Strict:          true,
		SolvedOnly:      true,
		BudgetTokens:    320,
		VerifyFreshness: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Abstained || len(res.Hits) == 0 || res.Hits[0].RecordID != "sol-nil-deref-worker" {
		t.Fatalf("expected solved hit sol-nil-deref-worker via normalized error signature, got abstained=%v reason=%s hits=%+v",
			res.Abstained, res.Reason, res.Hits)
	}
}
