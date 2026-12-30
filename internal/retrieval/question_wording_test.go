package retrieval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The wording of a question must not count as its subject, and the title of a
// section must find that section even when its words are common in the project.
func TestStrictQuestionWordingDoesNotHideASection(t *testing.T) {
	files := map[string]string{
		"docs/layout.md":  "# Kart\n\n## 9. PCB Trace Genişlikleri\n\nGüç hatları 2 mm olmalı.\n",
		"docs/install.md": "# Setup\n\n## Local Development\n\nStart the server with make dev.\n",
	}
	for i := range 12 {
		files[fmt.Sprintf("docs/n%02d.md", i)] = fmt.Sprintf("# Note %d\n\nPCB kart notu. Local server development note number %d.\n", i, i)
	}
	root, _, store := setupRetrievalFixture(t)
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		"PCB trace genişlikleri hakkında ne yazıyor?":                                                   "docs/layout.md",
		"Dün akşam müşteri yine sordu, cevap veremedim. PCB trace genişlikleri konusunu açıklar mısın?": "docs/layout.md",
		"What do we say about local development?":                                                       "docs/install.md",
		"A teammate asked me yesterday morning in the kitchen. Where is local development described?":   "docs/install.md",
	} {
		res, err := Search(context.Background(), store, SearchOpts{Query: q, Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) == 0 || res.Hits[0].Path != want {
			t.Errorf("%q: want %s first, got %+v (%s)", q, want, res.Hits, res.Reason)
		}
	}
	for _, q := range []string{
		"Can you tell me more about that project in detail?",
		"Bana projede bu konu hakkında bilgi verir misin?",
		"Suggest a present for my local teacher who likes server racks and long walks.",
	} {
		res, err := Search(context.Background(), store, SearchOpts{Query: q, Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) != 0 {
			t.Errorf("%q: want no evidence, got %+v", q, res.Hits)
		}
	}
}

func TestQuotedTextTasksCarryTheirOwnSubject(t *testing.T) {
	const quoted = "'The payment service was down because the connection pool was exhausted.'"
	for q, want := range map[string]bool{
		"Translate to German: " + quoted:                false,
		"Can you summarize this in one line: " + quoted: false,
		"Check the grammar: " + quoted:                  false,
		"Aşağıdaki cümleyi daha kısa yeniden yaz: 'Ödeme servisi bağlantı havuzu dolduğu için durdu.'": false,
		"Why do we get this message: " + quoted:                                        true,
		"Where is this handled: " + quoted:                                             true,
		"Summarize the payment retry policy":                                           true,
		"Translate SyncOrders to Rust: " + quoted:                                      true,
		"Bu metin nerede yazıyor: 'Ödeme servisi bağlantı havuzu dolduğu için durdu.'": true,
	} {
		if got := HasStrictSignal(q); got != want {
			t.Errorf("HasStrictSignal(%q) = %v, want %v", q, got, want)
		}
	}
}

// Words of a general request that are scattered over one long passage, and
// names of well-known products, are not evidence.
func TestStrictGeneralRequestsNeedWordsThatMeet(t *testing.T) {
	filler := strings.Repeat("Unrelated prose keeps this paragraph going without any further meaning at all. ", 4)
	files := map[string]string{
		"docs/mixed.md":   "# Notes\n\nThe rolling window is short. " + filler + "Daily jobs run early. " + filler + "Sensor temperatures are logged.\n",
		"docs/stack.md":   "# Stack\n\nThe dashboard is written in TypeScript and hosted on GitHub.\n",
		"docs/meet.md":    "# Export\n\nThe nightly export compresses invoices before the archive upload starts.\n",
		"src/webhook.ts":  "export class WebHook {\n  send(): void {\n    const fileEntries = 1\n  }\n}\n",
		"docs/webhook.md": "# Delivery\n\nWebHook retries a failed call after ten seconds.\n",
	}
	for i := range 8 {
		files[fmt.Sprintf("docs/n%02d.md", i)] = fmt.Sprintf("# Note %d\n\nPlain text number %d.\n", i, i)
	}
	root, _, store := setupRetrievalFixture(t)
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Sync(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		"Plot a rolling average of daily temperatures with matplotlib.": "",
		"Write a debounce helper in TypeScript with cancel support.":    "",
		"How do I cache Rust modules in GitHub Actions?":                "",
		"Which invoices are compressed before the archive upload?":      "docs/meet.md",
		"How does WebHook behave?":                                      "webhook",
		"Where is fileEntries defined?":                                 "src/webhook.ts",
	} {
		res, err := Search(context.Background(), store, SearchOpts{Query: q, Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		if want == "" && len(res.Hits) != 0 {
			t.Errorf("%q: want no evidence, got %+v", q, res.Hits)
		}
		if want != "" && (len(res.Hits) == 0 || !strings.Contains(res.Hits[0].Path, want)) {
			t.Errorf("%q: want %s, got %+v (%s)", q, want, res.Hits, res.Reason)
		}
	}
}
