package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestCLIBenchmark(t *testing.T) {
	base := testutil.TempDir(t)
	repo := filepath.Join(base, "repo")
	t.Setenv("KEEPNEURO_STATE_DIR", filepath.Join(base, "state"))
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "policy.md"), []byte("# Refund approval rules\n\nRefunds above 500 EUR need a second approval.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An assistant that must never be started by this test.
	bin := filepath.Join(base, "bin")
	marker := filepath.Join(base, "started")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	name, script := "claude", "#!/bin/sh\ntouch '"+marker+"'\n"
	if runtime.GOOS == "windows" {
		name, script = "claude.bat", "@echo started> \""+marker+"\"\r\n"
	}
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	kn := func(stdin string, args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := run(append(args, "--root", repo), strings.NewReader(stdin), &out, &errBuf)
		return code, out.String(), errBuf.String()
	}
	if code, _, _ := kn("", "benchmark"); code == 0 {
		t.Error("a project without kn init must be refused")
	}
	if code, _, msg := kn("", "init", "--harness", "none"); code != 0 {
		t.Fatal(msg)
	}
	if code, out, msg := kn("", "benchmark"); code != 0 || !strings.Contains(out, "1 of 1") || !strings.Contains(out, "no model used") {
		t.Errorf("code %d out %s err %s", code, out, msg)
	}
	code, out, _ := kn("", "benchmark", "--json")
	var rep struct {
		Search struct{ Files int }
	}
	if err := json.Unmarshal([]byte(out), &rep); code != 0 || err != nil || rep.Search.Files != 1 {
		t.Errorf("code %d json %v: %s", code, err, out)
	}
	for _, answer := range []string{"", "n\n"} {
		if code, out, _ := kn(answer, "benchmark", "--live"); code != 0 || !strings.Contains(out, "Not started.") || !strings.Contains(out, "Refund approval rules") {
			t.Errorf("answer %q: code %d out %s", answer, code, out)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the assistant was started without consent")
	}
	for _, args := range [][]string{{"benchmark", "--yes"}, {"benchmark", "--live", "--questions", "11"}, {"benchmark", "extra"}} {
		if code, _, _ := kn("", args...); code != 2 {
			t.Errorf("%v: code %d, want 2", args, code)
		}
	}
	if code, _, msg := kn("", "benchmark", "--live", "--assistant", "nobody"); code != 1 || !strings.Contains(msg, "nobody") {
		t.Errorf("unknown assistant: %d %s", code, msg)
	}
}
