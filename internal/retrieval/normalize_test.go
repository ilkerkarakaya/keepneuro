package retrieval

import (
	"reflect"
	"testing"
)

func TestNormalizeTokensTurkishMorphology(t *testing.T) {
	pairs := [][2]string{
		{"karar", "kararı"},
		{"karar", "kararlar"},
		{"karar", "kararları"},
		{"kitap", "kitabı"},
		{"temizlik", "temizliği"},
		{"İstanbul", "istanbul"},
		{"veritabanı", "veritabanları"},
		{"sorgu", "sorguya"},
		{"veri", "veriye"},
	}
	for _, p := range pairs {
		a := NormalizeTokens(p[0])
		b := NormalizeTokens(p[1])
		if len(a) == 0 || len(b) == 0 {
			t.Fatalf("empty tokens for pair %q/%q: %v vs %v", p[0], p[1], a, b)
		}
		if !reflect.DeepEqual(a, b) {
			t.Errorf("expected Turkish pair %q and %q to normalize identically, got %v vs %v", p[0], p[1], a, b)
		}
	}
}

func TestNormalizeTokensEnglishNoFalseMerge(t *testing.T) {
	falsePairs := [][2]string{
		{"table", "tab"},
		{"state", "sta"},
		{"rate", "ra"},
		{"gate", "ga"},
		{"create", "crea"},
		{"update", "upda"},
		{"sqlite", "sqli"},
		{"decode", "deco"},
		{"cache", "cach"},
		{"parse", "pars"},
	}
	for _, p := range falsePairs {
		a := NormalizeTokens(p[0])
		b := NormalizeTokens(p[1])
		if reflect.DeepEqual(a, b) {
			t.Errorf("English false merge: %q (%v) must NOT equal %q (%v)", p[0], a, p[1], b)
		}
		if len(a) != 1 || a[0] != p[0] {
			t.Errorf("expected %q to stay intact, got %v", p[0], a)
		}
	}

	// Faz 1: language-aware Turkish stemming must NOT mangle common English technical nouns.
	for _, w := range []string{"module", "response", "lambda", "kotlin", "dockerfile", "pipeline", "runtime", "database", "warden", "golden"} {
		got := NormalizeTokens("Explain how " + w + " behaves")
		found := false
		for _, tok := range got {
			if tok == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("English word %q was mangled in query tokens: %v", w, got)
		}
	}
}

func TestNormalizeTokensCamelCaseAndDigitSplitting(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"parseJWT2Token", []string{"parse", "jwt", "2", "token"}},
		{"parseAuthToken", []string{"parse", "auth", "token"}},
		{"v2Config", []string{"v", "2", "config"}},
		{"http2Client", []string{"http", "2", "client"}},
		{"internal/auth/token_store.go", []string{"internal", "auth", "token", "store", "go"}},
	}
	for _, tc := range cases {
		got := NormalizeTokens(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("NormalizeTokens(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeTokensConversationalStopwords(t *testing.T) {
	prompts := []string{
		"merhaba nasılsın",
		"teşekkürler devam et",
		"refactor this loop",
		"what time is it",
		"ok thanks",
		"please format this file",
		"fix the typo",
		"continue",
	}
	for _, q := range prompts {
		if got := NormalizeTokens(q); len(got) != 0 {
			t.Errorf("expected conversational/filler prompt %q to yield 0 tokens, got %v", q, got)
		}
	}
}

func TestExpandQueryVariants(t *testing.T) {
	cases := []struct {
		tok  string
		want []string
	}{
		{"kitap", []string{"kitap", "kitab"}},
		{"temizlik", []string{"temizlik", "temizlig"}},
		{"karar", []string{"karar"}},
	}
	for _, tc := range cases {
		got := ExpandQueryVariants(tc.tok)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ExpandQueryVariants(%q) = %v, want %v", tc.tok, got, tc.want)
		}
	}
}

func TestTurkishContextWordsHaveZeroFixtureOverfit(t *testing.T) {
	for _, banned := range []string{"odeme", "temizlik", "temizligi", "sorguya", "gece"} {
		if trContextWords[banned] {
			t.Errorf("trContextWords must not contain domain/fixture-specific word %q", banned)
		}
	}
}

func TestEstimateTokens(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("EstimateTokens(\"\") = %d, want 0", got)
	}
	cases := []struct {
		in   string
		want int
	}{
		{"a", 1},       // ceil(1/3.5) = 1
		{"abc", 1},     // ceil(3/3.5) = 1
		{"abcd", 2},    // ceil(4/3.5) = 2
		{"1234567", 2}, // ceil(7/3.5) = 2
		{"12345678", 3},
		{"İstanbul", 3}, // 9 UTF-8 bytes -> ceil(9/3.5) = 3
	}
	for _, tc := range cases {
		if got := EstimateTokens(tc.in); got != tc.want {
			t.Errorf("EstimateTokens(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
