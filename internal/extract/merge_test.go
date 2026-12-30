package extract

import (
	"strings"
	"testing"
)

func TestManagedMergeConflictScope(t *testing.T) {
	conflict := "<<<<<<< ours\nfirst\n||||||| base\nold\n=======\nsecond\n>>>>>>> theirs\n"
	for _, s := range []string{conflict, strings.ReplaceAll(conflict, "\n", "\r\n")} {
		if !HasMergeConflict([]byte(s)) {
			t.Fatal("diff3 conflict missed")
		}
		for _, path := range []string{".brain/memory/rules.md", "brain/wiki/facts.md", ".brain/memory/decisions/example.md"} {
			got, err := extractMarkdown(path, []byte(s))
			if err != nil || got.Status != StatusNoText || len(got.Passages) > 0 || len(got.Claims) > 0 {
				t.Fatalf("%s: %v %v", path, got, err)
			}
		}
		got, err := extractMarkdown("docs/how-to-merge.md", []byte(s))
		if err != nil || len(got.Passages) == 0 {
			t.Fatal("ordinary Markdown hidden")
		}
	}
	for _, example := range []string{"=======\n", "<<<<<<< example\n", "~~~text\n" + conflict + "~~~\n"} {
		if HasMergeConflict([]byte(example)) {
			t.Errorf("false positive %q", example)
		}
	}
}

// YAML in the header is not Markdown. A fence there must not hide a conflict.
func TestMergeConflictAfterFenceInHeader(t *testing.T) {
	const conflict = "<<<<<<< ours\nA\n=======\nB\n>>>>>>> theirs\n"
	for _, s := range []string{
		"---\nnote: |\n  ~~~\n---\n\nText\n\n" + conflict,
		"---\nnote: |\n  ```\n" + conflict + "---\n\nText\n",
		"\ufeff---\nnote: |\n  ~~~\n---\n" + conflict,
		"---\nnote: |\n  ~~~\n---\n\n~~~\ncode\n~~~\n\n" + conflict,
	} {
		for _, text := range []string{s, strings.ReplaceAll(s, "\n", "\r\n")} {
			if !HasMergeConflict([]byte(text)) {
				t.Errorf("missed conflict in %q", text)
			}
		}
	}
	if HasMergeConflict([]byte("---\nnote: x\n---\n\n~~~text\n" + conflict + "~~~\n")) {
		t.Error("a fenced example in the body is not a conflict")
	}
}
