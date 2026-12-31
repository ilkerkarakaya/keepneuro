package schema

// SchemaVersion is the wire and on-disk schema version for KeepNeuro v2 records.
const SchemaVersion = 2

// LineRange identifies a 1-based inclusive line span within a relative file path.
type LineRange struct {
	Path  string `json:"path" yaml:"path"`
	Start int    `json:"start" yaml:"start"`
	End   int    `json:"end" yaml:"end"`
}

// EventV2 is a normalized hook or session event emitted by any supported harness.
// Prompt is transient (never serialized); PromptHash persists a digest instead.
type EventV2 struct {
	SchemaVersion  int         `json:"schema_version" yaml:"schema_version"`
	EventType      string      `json:"event_type" yaml:"event_type"`
	Harness        string      `json:"harness" yaml:"harness"`
	SessionID      string      `json:"session_id" yaml:"session_id"`
	TurnID         string      `json:"turn_id,omitempty" yaml:"turn_id,omitempty"`
	UserTurnSeq    int         `json:"user_turn_seq,omitempty" yaml:"user_turn_seq,omitempty"`
	MessageRole    string      `json:"message_role,omitempty" yaml:"message_role,omitempty"`
	Prompt         string      `json:"-" yaml:"-"`
	PromptHash     string      `json:"prompt_hash,omitempty" yaml:"prompt_hash,omitempty"`
	ToolName       string      `json:"tool_name,omitempty" yaml:"tool_name,omitempty"`
	Command        string      `json:"command,omitempty" yaml:"command,omitempty"`
	Cwd            string      `json:"cwd,omitempty" yaml:"cwd,omitempty"`
	ExitCode       int         `json:"exit_code" yaml:"exit_code"`
	TestID         string      `json:"test_id,omitempty" yaml:"test_id,omitempty"`
	TestStatus     string      `json:"test_status,omitempty" yaml:"test_status,omitempty"`
	ErrorSummary   string      `json:"error_summary,omitempty" yaml:"error_summary,omitempty"`
	RuleText       string      `json:"rule_text,omitempty" yaml:"rule_text,omitempty"`
	ChangedPaths   []string    `json:"changed_paths,omitempty" yaml:"changed_paths,omitempty"`
	ChangedRanges  []LineRange `json:"changed_ranges,omitempty" yaml:"changed_ranges,omitempty"`
	Timestamp      string      `json:"timestamp" yaml:"timestamp"`
	IdempotencyKey string      `json:"idempotency_key,omitempty" yaml:"idempotency_key,omitempty"`
}

// EvidenceV2 anchors a memory claim to a verifiable source span and hash.
type EvidenceV2 struct {
	Path      string `json:"path" yaml:"path"`
	LineStart int    `json:"line_start,omitempty" yaml:"line_start,omitempty"`
	LineEnd   int    `json:"line_end,omitempty" yaml:"line_end,omitempty"`
	Page      int    `json:"page,omitempty" yaml:"page,omitempty"`
	SHA256    string `json:"sha256,omitempty" yaml:"sha256,omitempty"`
	Excerpt   string `json:"excerpt,omitempty" yaml:"excerpt,omitempty"`
}

// MemoryRecordV2 is the canonical structured frontmatter for brain markdown records.
type MemoryRecordV2 struct {
	SchemaVersion   int               `json:"schema_version" yaml:"schema_version"`
	ID              string            `json:"id" yaml:"id"`
	Kind            string            `json:"kind" yaml:"kind"`
	Title           string            `json:"title" yaml:"title"`
	Status          string            `json:"status" yaml:"status"`
	Confidence      string            `json:"confidence,omitempty" yaml:"confidence,omitempty"`
	Autonomy        string            `json:"autonomy" yaml:"autonomy"`
	CreatedBy       string            `json:"created_by,omitempty" yaml:"created_by,omitempty"`
	Scope           string            `json:"scope,omitempty" yaml:"scope,omitempty"`
	RootCause       string            `json:"root_cause,omitempty" yaml:"root_cause,omitempty"`
	ErrorSignatures []string          `json:"error_signatures,omitempty" yaml:"error_signatures,omitempty"`
	FixRef          []string          `json:"fix_ref,omitempty" yaml:"fix_ref,omitempty"`
	SupersededBy    string            `json:"superseded_by,omitempty" yaml:"superseded_by,omitempty"`
	IdempotencyKey  string            `json:"idempotency_key,omitempty" yaml:"idempotency_key,omitempty"`
	Tags            []string          `json:"tags,omitempty" yaml:"tags,omitempty"`
	Evidence        []EvidenceV2      `json:"evidence,omitempty" yaml:"evidence,omitempty"`
	EvidenceHashes  map[string]string `json:"evidence_hashes,omitempty" yaml:"evidence_hashes,omitempty"`
	CreatedAt       string            `json:"created_at" yaml:"created_at"`
	UpdatedAt       string            `json:"updated_at" yaml:"updated_at"`
}

// RecallHitV2 represents one budget-accounted evidence-backed retrieval hit.
type RecallHitV2 struct {
	RecordID     string `json:"record_id" yaml:"record_id"`
	RecordSHA    string `json:"record_sha,omitempty" yaml:"record_sha,omitempty"`
	Kind         string `json:"kind" yaml:"kind"`
	Status       string `json:"status,omitempty" yaml:"status,omitempty"`
	SupersededBy string `json:"superseded_by,omitempty" yaml:"superseded_by,omitempty"`
	Title        string `json:"title" yaml:"title"`
	Path         string `json:"path" yaml:"path"`
	Heading      string `json:"heading,omitempty" yaml:"heading,omitempty"`
	LineStart    int    `json:"line_start,omitempty" yaml:"line_start,omitempty"`
	LineEnd      int    `json:"line_end,omitempty" yaml:"line_end,omitempty"`
	Page         int    `json:"page,omitempty" yaml:"page,omitempty"`
	// Unreadable is set when the PDF page has characters that could not be
	// decoded. Each one appears as U+FFFD in the page text.
	Unreadable bool `json:"unreadable_characters,omitempty" yaml:"unreadable_characters,omitempty"`
	// UnsupportedValues lists measurements in the snippet of a wiki page that
	// its own cited excerpts do not state. Such a hit is not verified.
	UnsupportedValues []string `json:"unsupported_values,omitempty" yaml:"unsupported_values,omitempty"`
	Snippet           string   `json:"snippet" yaml:"snippet"`
	Score             float64  `json:"score" yaml:"score"`
	Tokens            int      `json:"tokens" yaml:"tokens"`
	Verified          bool     `json:"verified" yaml:"verified"`
}

// RecallResultV2 is the structured output of a recall query, including abstention state.
type RecallResultV2 struct {
	SchemaVersion  int           `json:"schema_version" yaml:"schema_version"`
	Query          string        `json:"query" yaml:"query"`
	Strict         bool          `json:"strict" yaml:"strict"`
	Abstained      bool          `json:"abstained" yaml:"abstained"`
	Reason         string        `json:"reason,omitempty" yaml:"reason,omitempty"`
	BudgetTokens   int           `json:"budget_tokens" yaml:"budget_tokens"`
	UsedTokens     int           `json:"used_tokens" yaml:"used_tokens"`
	Hits           []RecallHitV2 `json:"hits" yaml:"hits"`
	UnmatchedTerms []string      `json:"unmatched_terms,omitempty" yaml:"unmatched_terms,omitempty"`
}
