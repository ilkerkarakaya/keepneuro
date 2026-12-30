package tier1_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/retrieval"
	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

// Report process startup separately without subtracting it from any gate.
// The search miss deliberately passes the zero-I/O conversational prefilter.
func newProcessControl(t *testing.T, run func([]byte) (string, string, int)) func(int) {
	t.Helper()
	const prompt = "Which tidal charts are used to calculate the coastal navigation route?"
	if !retrieval.HasStrictSignal(prompt) {
		t.Fatal("search miss filtered before retrieval")
	}
	dir := testutil.TempDir(t)
	src, bin := filepath.Join(dir, "empty.go"), filepath.Join(dir, "empty.exe")
	if err := os.WriteFile(src, []byte("package main\nfunc main() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", bin, src)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("control build: %v %s", err, out)
	}
	var baseline, miss []time.Duration
	t.Cleanup(func() {
		if len(miss) == 0 {
			return
		}
		_, b50, b95, _ := latencyStats(baseline)
		_, m50, m95, mMax := latencyStats(miss)
		t.Logf("control n=%d empty Go first/p50/p95=%.2f/%.2f/%.2f ms | search MISS first/p50/p95=%.2f/%.2f/%.2f ms", len(miss), ms(baseline[0]), ms(b50), ms(b95), ms(miss[0]), ms(m50), ms(m95))
		if mMax > 250*time.Millisecond || (os.Getenv("CI") == "" && m95 > 75*time.Millisecond) {
			t.Errorf("search MISS p95=%v max=%v exceeded latency gate", m95, mMax)
		}
	})
	return func(i int) {
		input := []byte(fmt.Sprintf(`{"session_id":"search-miss-%d","turn_id":"unrelated","prompt":%q}`, i, prompt))
		start := time.Now()
		if err := exec.Command(bin).Run(); err != nil {
			t.Fatal(err)
		}
		baseline = append(baseline, time.Since(start))
		start = time.Now()
		output, stderr, code := run(input)
		miss = append(miss, time.Since(start))
		if code != 0 || len(output) > 0 || len(stderr) > 0 {
			t.Fatalf("search miss %d: status %d, stdout %d stderr %d", i, code, len(output), len(stderr))
		}
	}
}

// warmUp fills the page cache once and reports what that first call cost.
func warmUp(t *testing.T, name string, run func()) {
	t.Helper()
	start := time.Now()
	run()
	t.Logf("untimed first %s call: %.2f ms", name, ms(time.Since(start)))
}
