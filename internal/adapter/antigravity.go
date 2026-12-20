package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

type agyToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type agyPayload struct {
	ConversationID     string          `json:"conversationId"`
	LastUserInput      string          `json:"lastUserInput"`
	InvocationNum      int             `json:"invocationNum"`
	InitialNumSteps    *int            `json:"initialNumSteps"`
	UserTurnSeq        int             `json:"userTurnSeq"`
	UserTurnSeqSnake   int             `json:"user_turn_seq"`
	TranscriptPath     string          `json:"transcriptPath"`
	WorkspacePath      string          `json:"workspacePath"`
	WorkspacePaths     []string        `json:"workspacePaths"`
	Cwd                string          `json:"cwd"`
	ToolCall           *agyToolCall    `json:"toolCall"`
	ToolName           string          `json:"toolName"`
	ToolInput          json.RawMessage `json:"toolInput"`
	ExitCode           *int            `json:"exitCode"`
	Error              string          `json:"error"`
	FullyIdle          bool            `json:"fullyIdle"`
	TerminationReason  string          `json:"terminationReason"`
	ContinuationActive bool            `json:"continuationActive"`
}

func handleAntigravityHook(ctx context.Context, h hookCtx, event string, raw []byte, stdout io.Writer) error {
	var p agyPayload
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil
		}
	}
	convID := firstNonEmpty(p.ConversationID, "agy-default")
	wsHint := p.WorkspacePath
	if wsHint == "" && len(p.WorkspacePaths) > 0 {
		wsHint = p.WorkspacePaths[0]
	}
	cwd := firstNonEmpty(h.eventCwd, wsHint, p.Cwd, h.canonRoot)
	switch normEventName(event) {
	case "preinvocation":
		// Fail closed: never inject on tool-loop re-invocations (invocationNum > 1)
		// or without a verified user-turn sequence / initialNumSteps.
		if p.InvocationNum > 1 || strings.TrimSpace(p.LastUserInput) == "" {
			return nil
		}
		uSeq := p.UserTurnSeq
		if uSeq <= 0 {
			uSeq = p.UserTurnSeqSnake
		}
		var turnKey string
		switch {
		case uSeq > 0:
			turnKey = fmt.Sprintf("agy-turn-%d", uSeq)
		case p.InitialNumSteps != nil && *p.InitialNumSteps >= 0 && (p.InvocationNum == 0 || p.InvocationNum == 1):
			turnKey = fmt.Sprintf("agy-step-%d", *p.InitialNumSteps)
		default:
			return nil
		}
		queueRuleIfPresent(ctx, h, "antigravity", convID, turnKey, cwd, p.LastUserInput)
		text := deliverRecall(ctx, h, convID, turnKey, p.LastUserInput, false)
		if strings.TrimSpace(text) == "" || stdout == nil {
			return nil
		}
		out := map[string]any{
			"injectSteps": []map[string]any{
				{"systemMessage": map[string]string{"systemMessage": text}},
			},
		}
		if b, err := json.Marshal(out); err == nil {
			_, err = stdout.Write(append(b, '\n'))
			return err
		}
	case "posttooluse":
		// Observe/queue ONLY; NEVER emit overwriteResult or stdout; ignore read tools & unverified errors.
		toolName, toolArgs := p.ToolName, p.ToolInput
		if p.ToolCall != nil {
			toolName = firstNonEmpty(p.ToolCall.Name, toolName)
			if len(p.ToolCall.Args) > 0 {
				toolArgs = p.ToolCall.Args
			}
		}
		ev := schema.EventV2{EventType: "post_tool_use", Harness: "antigravity", SessionID: convID, ToolName: toolName, Cwd: cwd}
		if isWriteTool(toolName) {
			if rel := toRelPathFrom(h.canonRoot, cwd, extractToolInputPathField(toolArgs, "Path", "TargetFile", "file_path", "path")); rel != "" {
				ev.ChangedPaths = []string{rel}
				_ = QueueEventContext(ctx, h.stateDir, ev)
				return nil
			}
		}
		if cmd := extractToolInputField(toolArgs, "CommandLine", "command"); cmd != "" && isTestCommand(cmd) {
			errText := strings.TrimSpace(p.Error)
			var exitCode int
			hasExitCode := false
			if p.ExitCode != nil {
				exitCode, hasExitCode = *p.ExitCode, true
			} else if errText != "" {
				if parsed, ok := parseExitCodeFromText(errText); ok {
					exitCode, hasExitCode = parsed, true
				} else {
					exitCode, hasExitCode = 1, true
				}
			}
			if hasExitCode {
				ev.Command, ev.ExitCode, ev.TestID = cmd, exitCode, deriveTestID(cmd, errText)
				if exitCode == 0 && errText == "" {
					ev.TestStatus = "pass"
				} else if exitCode != 0 {
					ev.TestStatus = "fail"
					ev.ErrorSummary = extractErrorSummary(errText)
				}
				_ = QueueEventContext(ctx, h.stateDir, ev)
			}
		}
	case "stop":
		// Never emit decision: "continue"; sync only when truly idle and not continuing/tool_call.
		reason := strings.ToLower(strings.TrimSpace(p.TerminationReason))
		if p.FullyIdle && !p.ContinuationActive && reason != "continue" && reason != "tool_call" {
			if !h.worktreeBootstrapped {
				triggerBgSync(h.canonRoot)
			}
		}
	}
	return nil
}
