package retrieval

import "github.com/ilkerkarakaya/keepneuro/internal/schema"

// Shorter call forms used only by the tests of this package.

// PackHits deduplicates, skips already-delivered (record_id, record_sha) pairs,
// and packs highest-scoring hits strictly within budgetTokens and maxHits.
func PackHits(candidates []schema.RecallHitV2, budgetTokens, maxHits int, skipIDs map[string]string) ([]schema.RecallHitV2, int) {
	return PackHitsWithQuery(candidates, nil, budgetTokens, maxHits, skipIDs, budgetTokens >= 60, false)
}

// PackHitsWithQuery performs fair-share multi-evidence packing with verified source line numbers,
// query-centered evidence windows, and strict total-envelope token accounting.
func PackHitsWithQuery(candidates []schema.RecallHitV2, queryTerms []string, budgetTokens, maxHits int, skipIDs map[string]string, withEnvelopeHeader, preferDistinctFiles bool) ([]schema.RecallHitV2, int) {
	return PackHitsWithOptions(candidates, queryTerms, budgetTokens, maxHits, skipIDs, withEnvelopeHeader, false, preferDistinctFiles)
}
