package consistency

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ilkerkarakaya/keepneuro/internal/testutil"
)

func TestPlanWikiWrite(t *testing.T) {
	doc := []byte("---\ntitle: Report\n---\nOld\n")
	old := sealWiki(doc)
	next := sealWiki(bytes.ReplaceAll(doc, []byte("Old"), []byte("New")))
	for _, tc := range []struct {
		name    string
		current []byte
		replace bool
		want    writeDecision
		reject  bool
	}{
		{"new", nil, false, createWiki, false},
		{"absent replace", nil, true, 0, true},
		{"CRLF", bytes.ReplaceAll(next, []byte("\n"), []byte("\r\n")), false, unchangedWiki, false},
		{"update", old, false, updateWiki, false},
		{"legacy", doc, false, 0, true},
		{"approved", doc, true, replaceWiki, false},
		{"comment", bytes.ReplaceAll(old, []byte("title:"), []byte("# note\ntitle:")), false, 0, true},
		{"duplicate", []byte("---\na: 1\na: 2\n---\n"), true, 0, true},
		{"invalid stamp", []byte("---\ngenerated_sha256: nope\n---\n"), true, 0, true},
		{"invalid header", []byte("---\ntitle: [\n---\n"), true, 0, true},
		{"malformed BOM", []byte("\xef\xbb\xbf---\ntitle: [\n---\n"), true, 0, true},
		{"merge", []byte("<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> main\n"), true, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planWikiWrite(tc.current, next, tc.current != nil, tc.replace)
			if (err != nil) != tc.reject || (!tc.reject && got != tc.want) {
				t.Fatalf("got %v, %v", got, err)
			}
			if tc.name == "legacy" && !errors.Is(err, errWikiConflict) {
				t.Fatalf("wrong conflict: %v", err)
			}
		})
	}
}

func TestIngestReplaceRecovery(t *testing.T) {
	meta := testutil.TempDir(t)
	txPath := filepath.Join(meta, ingestTxFile)
	old := []byte("Before\r\n")
	hash := sha256HexBytes(old)
	tx := &ingestTxRecord{Committed: true, RetainPrevious: true, Entries: []ingestTxEntry{{TargetRel: ".brain/wiki/page.md", Existed: true, PreHash: hash}}}
	if err := os.WriteFile(txPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := finishWikiCommit(meta, txPath, tx); err == nil {
		t.Fatal("silently lost previous version")
	}
	if _, err := os.Stat(txPath); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(meta, ingestBackupsDir)
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, hash+".bak"), old, 0600); err != nil {
		t.Fatal(err)
	}
	if err := finishWikiCommit(meta, txPath, tx); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(meta, WikiPreviousDir, sha256HexBytes([]byte(".brain/wiki/page.md"))+".bak"))
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("backup: %q %v", got, err)
	}
	for _, p := range []string{stage, txPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("debris: %v", err)
		}
	}
}
