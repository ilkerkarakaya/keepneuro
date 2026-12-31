package retrieval

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSearchTestFileRanking(t *testing.T) {
	root, _, st := setupRetrievalFixture(t)
	ctx := context.Background()
	// Equal passages and path lengths in tokens make relevance identical.
	// Without a ranking preference, the fixture wins the path tie-break.
	const fixture = "fixtures/ADR-421/delivery.go"
	const source = "services/ADR-421/delivery.go"
	writePair := func(body string) {
		t.Helper()
		for _, name := range []string{fixture, source} {
			full := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	const body = "package delivery\n// Retry parcel dispatch manifest on EPIPE.\nfunc RelayParcel() { SubmitParcel() }\n"
	writePair(body)
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatal(err)
	}

	check := func(t *testing.T, opts SearchOpts, preferSource bool) {
		t.Helper()
		r, err := Search(ctx, st, opts)
		if err != nil {
			t.Fatal(err)
		}
		if r.Abstained || len(r.Hits) < 2 || !r.Hits[0].Verified || !r.Hits[1].Verified {
			t.Fatalf("%q: want both verified passages, got %+v", opts.Query, r)
		}
		a, b := r.Hits[0], r.Hits[1]
		if preferSource {
			if a.Path != source || b.Path != fixture || a.Score <= b.Score || b.Score < opts.StrictFloor {
				t.Errorf("%q: want source ahead of eligible fixture, got %s (%g), %s (%g)", opts.Query, a.Path, a.Score, b.Path, b.Score)
			}
		} else if a.Path != fixture || b.Path != source || a.Score != b.Score {
			t.Errorf("%q: want original tie, got %s (%g), %s (%g)", opts.Query, a.Path, a.Score, b.Path, b.Score)
		}
	}

	const topic = "parcel dispatch manifest"
	for _, q := range []string{topic, "latest " + topic, "inspect " + topic} {
		check(t, SearchOpts{Query: q, Strict: true}, true)
	}
	check(t, SearchOpts{Query: topic, VerifyFreshness: true}, true)
	for _, cue := range []string{
		"test", "tests", "testing", "spec", "specs", "specification", "testdata",
		"testi", "testinde", "testleri nerede?", "testlerini göster", "testlerinde", "testlerimizi",
		"sınama", "sınamaları", "spec'leri", "spesifikasyonu", "spesifikasyonları",
	} {
		check(t, SearchOpts{Query: topic + " " + cue, Strict: true}, false)
	}
	for _, q := range []string{"delivery.go " + topic, "RelayParcel", "SubmitParcel", "ADR-421", "EPIPE"} {
		check(t, SearchOpts{Query: q, Strict: true}, false)
	}
	for _, q := range []string{"parcel dispatch lunar craters", "ADR-422"} {
		r, err := Search(ctx, st, SearchOpts{Query: q, Strict: true})
		if err != nil || !r.Abstained || r.Reason != "below_strict_floor" || len(r.Hits) != 0 {
			t.Errorf("%q: want strict abstention, got %+v, err=%v", q, r, err)
		}
	}

	// Live passages are rescored before packing. A ranking adjustment must
	// neither vanish there nor remove a match just above the strict floor.
	writePair(body + "// updated\n")
	check(t, SearchOpts{Query: topic, Strict: true, StrictFloor: 0.50}, true)
}

func TestSearchSourceOutranksRepeatedTestMentions(t *testing.T) {
	root, _, st := setupRetrievalFixture(t)
	ctx := context.Background()
	for name, body := range map[string]string{
		"dispatch.go":      "package delivery\n// Schedule parcel dispatch after validation.\nfunc schedule() {}\n",
		"dispatch_test.go": "package delivery\n// Schedule parcel dispatch.\n// Schedule parcel dispatch.\nfunc verify() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Sync(ctx, root, true); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		"schedule parcel dispatch":          "dispatch.go",
		"schedule parcel dispatch tests":    "dispatch_test.go",
		"schedule parcel dispatch testleri": "dispatch_test.go",
		"dispatch_test.go parcel dispatch":  "dispatch_test.go",
	} {
		r, err := Search(ctx, st, SearchOpts{Query: q, Strict: true, MaxHits: 1})
		if err != nil || len(r.Hits) != 1 || r.Hits[0].Path != want || !r.Hits[0].Verified {
			t.Errorf("%q: want %s first, got %+v, err=%v", q, want, r, err)
		}
	}
}

func TestIsTestPath(t *testing.T) {
	for _, name := range []string{
		"billing/payment_test.go", "test_ledger.py", "lib/ledger_test.py", "src/ledger_test.rs",
		"cart.test.js", "view.spec.tsx", "lib/store.test.cjs", "zone.spec.mjs", "time.TEST.TS",
		"test/cli.go", "lib/Tests/tool.cs", "src/__tests__/app.ts", "pkg/spec/requests.rb",
		"testdata/sample.json", "lib/fixtures/setup.sql",
	} {
		if !IsTestPath(name) {
			t.Errorf("missed test path %q", name)
		}
	}
	for _, name := range []string{
		"latest.go", "contest/ledger.go", "test_helpers.go", "lib/attest_ledger.py",
		"inspector.ts", "app.spec.md", "lib/testimony.ts", "docs/specification.md", "cart.test.ts.bak",
	} {
		if IsTestPath(name) {
			t.Errorf("misclassified %q as a test", name)
		}
	}
}
