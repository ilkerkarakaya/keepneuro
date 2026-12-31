package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCLIIngestAsksBeforeReading(t *testing.T) {
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CODEX_THREAD_ID", "CODEX_SANDBOX", "CODEX_MANAGED_BY_NPM", "CODEX_CI", "ANTIGRAVITY_AGENT", "ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_LS_ADDRESS", "AGY_SESSION_ID"} {
		t.Setenv(k, "")
	}
	write := func(rel, text string) {
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	kn := func(want int, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(append(args, "--root", repo), nil, &out, &errOut); code != want {
			t.Fatalf("kn %s: exit %d, want %d\n%s%s", strings.Join(args, " "), code, want, out.String(), errOut.String())
		}
		return out.String() + errOut.String()
	}
	write("docs/small.md", "# Small\n\nThe SecretMarker heartbeat is 15 s.\n")
	kn(0, "init", "--harness", "none")

	preview := kn(0, "ingest", "docs")
	if strings.Contains(preview, "SecretMarker") || !strings.Contains(preview, "docs/small.md") || strings.Contains(preview, "--deep") {
		t.Fatalf("preview:\n%s", preview)
	}
	kn(3, "ingest", "--next")
	id := regexp.MustCompile(`--start (\w+)`)
	kn(3, "ingest", "docs", "--start", "000000000000")
	kn(3, "ingest", "--next")
	kn(0, "ingest", "docs", "--start", id.FindStringSubmatch(preview)[1])
	if got := kn(0, "ingest", "--next"); !strings.Contains(got, "SecretMarker") || !strings.Contains(got, "--received 1") {
		t.Fatalf("first package:\n%s", got)
	}
	if got := kn(0, "ingest", "--next", "--received", "1"); !strings.Contains(got, "Everything in the plan was handed out") {
		t.Fatalf("end of the run:\n%s", got)
	}
	if got := kn(0, "ingest", "--coverage"); !strings.Contains(got, "3 of 3 lines handed out") {
		t.Fatalf("coverage:\n%s", got)
	}

	// An assistant gets totals, but no file names.
	t.Setenv("CLAUDECODE", "1")
	if got := kn(0, "ingest", "docs", "--restart"); strings.Contains(got, "small.md") || !strings.Contains(got, "Goes to claude") {
		t.Fatalf("preview for an assistant:\n%s", got)
	}
	t.Setenv("CLAUDECODE", "")

	// A larger project is read by subject, unless everything is asked for.
	for d := range 6 {
		var b strings.Builder
		fmt.Fprintf(&b, "# LM51%d4 report\n\n", d%2)
		for i := range 300 {
			fmt.Fprintf(&b, "Sample %d of LM51%d4 in document %d reads %d.%d V at %d mA.\n", i, d%2, d, i, d, i*7+d)
		}
		write(fmt.Sprintf("docs/report%d.md", d), b.String())
	}
	focused := kn(0, "ingest", "docs")
	if !strings.Contains(focused, "about one subject: LM5104, LM5114") || !strings.Contains(focused, "Reading everything instead (--deep)") {
		t.Fatalf("focused preview:\n%s", focused)
	}
	if deep := kn(0, "ingest", "docs", "--deep"); strings.Contains(deep, "one subject") || !strings.Contains(deep, "--deep --start") {
		t.Fatalf("deep preview:\n%s", deep)
	}
	topic := kn(0, "ingest", "docs", "--topic", "heartbeat, nabız")
	if !strings.Contains(topic, `--topic "heartbeat, nabız" --start`) || !strings.Contains(topic, "subject: heartbeat") {
		t.Fatalf("topic preview:\n%s", topic)
	}
	kn(2, "ingest", "docs", "--deep", "--topic", "x")
	kn(2, "ingest", "docs", "--next")
	kn(2, "ingest", "--received", "1")
}
