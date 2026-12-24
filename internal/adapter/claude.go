package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

type claudePayload struct {
	SessionID    string          `json:"session_id"`
	TurnID       string          `json:"turn_id"`
	Prompt       string          `json:"prompt"`
	Cwd          string          `json:"cwd"`
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse json.RawMessage `json:"tool_response"`
	Error        string          `json:"error"`
	ExitCode     *int            `json:"exit_code"`
	IsInterrupt  bool            `json:"is_interrupt"`
}

func handleClaudeHook(ctx context.Context, h hookCtx, event string, raw []byte, stdout io.Writer) error {
	var p claudePayload
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil
		}
	}
	sess, cwd := firstNonEmpty(p.SessionID, "claude-default"), firstNonEmpty(h.eventCwd, p.Cwd, h.canonRoot)
	switch normEventName(event) {
	case "userpromptsubmit":
		if strings.TrimSpace(p.Prompt) == "" {
			return nil
		}
		queueRuleIfPresent(ctx, h, "claude", sess, p.TurnID, cwd, p.Prompt)
		turnKey := firstNonEmpty(p.TurnID, "claude-"+promptHash(p.Prompt)[:16])
		return writeHookAdditionalContext(stdout, "UserPromptSubmit", deliverRecall(ctx, h, sess, turnKey, p.Prompt, false))
	case "posttooluse":
		ev := schema.EventV2{EventType: "post_tool_use", Harness: "claude", SessionID: sess, TurnID: strings.TrimSpace(p.TurnID), ToolName: p.ToolName, Cwd: cwd}
		if isWriteTool(p.ToolName) {
			var changed []string
			seen := map[string]bool{}
			addRel := func(rawPath string) {
				if rel := toRelPathFrom(h.canonRoot, cwd, rawPath); rel != "" && !seen[rel] {
					seen[rel] = true
					changed = append(changed, rel)
				}
			}
			addRel(extractToolInputPathField(p.ToolInput, "file_path", "path", "notebook_path"))
			for _, ep := range extractMultiEditPaths(p.ToolInput) {
				addRel(ep)
			}
			if len(changed) > 0 {
				ev.ChangedPaths = changed
				queueHookEvent(ctx, h.stateDir, ev)
				return writeHookAdditionalContext(stdout, "PostToolUse", checkEditedEvidenceGuard(ctx, h, sess, ev.ChangedPaths))
			}
		} else if strings.EqualFold(strings.TrimSpace(p.ToolName), "bash") {
			if cmd := extractToolInputField(p.ToolInput, "command"); cmd != "" && isTestCommand(cmd) {
				// Only record an automatic test pass when there is no error/interrupt signal and
				// neither exit_code nor tool_response reports a failure or ambiguous/unparseable status.
				hasExplicitTopZero := p.ExitCode != nil && *p.ExitCode == 0
				if !p.IsInterrupt && strings.TrimSpace(p.Error) == "" && (p.ExitCode == nil || *p.ExitCode == 0) && isClaudeBashResponseCleanPass(p.ToolResponse, hasExplicitTopZero) {
					ev.Command, ev.TestID, ev.TestStatus = cmd, deriveTestID(cmd, ""), "pass"
					queueHookEvent(ctx, h.stateDir, ev)
				}
			} else {
				// Mixed Bash + Edit turns require a scan. Do not store shell input.
				queueHookEvent(ctx, h.stateDir, ev)
			}
		}
	case "posttoolusefailure":
		if p.IsInterrupt {
			return nil
		}
		cmd, code := extractToolInputField(p.ToolInput, "command"), 1
		if p.ExitCode != nil && *p.ExitCode != 0 {
			code = *p.ExitCode
		} else if parsed, ok := parseExitCodeFromText(p.Error); ok && parsed != 0 {
			code = parsed
		}
		queueHookEvent(ctx, h.stateDir, schema.EventV2{
			EventType: "post_tool_use_failure", Harness: "claude", SessionID: sess, TurnID: strings.TrimSpace(p.TurnID),
			ToolName: p.ToolName, Command: cmd, Cwd: cwd, ExitCode: code,
			TestID: deriveTestID(cmd, p.Error), TestStatus: "fail", ErrorSummary: extractErrorSummary(p.Error),
		})
		errQuery := strings.TrimSpace(p.Error + "\n" + cmd)
		return writeHookAdditionalContext(stdout, "PostToolUseFailure", deliverRecall(ctx, h, sess, "claude-err-"+promptHash(errQuery)[:16], errQuery, true))
	case "stop", "sessionend":
		if !h.worktreeBootstrapped {
			triggerBgSync(h.canonRoot)
		}
	}
	return nil
}

// A missing or null response requires an explicit top-level zero exit code.
// Otherwise require an explicit success signal and reject conflicting details.
func isClaudeBashResponseCleanPass(raw json.RawMessage, hasExplicitTopZero bool) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return hasExplicitTopZero
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return false
	}
	for _, key := range []string{"backgroundTaskId", "backgroundOutputPath", "backgroundCwdHint", "background_task_id"} {
		if v, ok := obj[key]; ok && v != nil {
			return false
		}
	}
	for _, bKey := range []string{"interrupted", "is_error", "isError"} {
		if v, ok := obj[bKey]; ok {
			b, isBool := v.(bool)
			if !isBool || b {
				return false
			}
		}
	}
	if errVal, ok := obj["error"]; ok && errVal != nil {
		if s, isStr := errVal.(string); !isStr || strings.TrimSpace(s) != "" {
			return false
		}
	}
	sawExplicitZero := hasExplicitTopZero
	for _, k := range []string{"exit_code", "exitCode", "code"} {
		if v, ok := obj[k]; ok {
			if v == nil {
				// Explicit null exit code is ambiguous/incomplete -> fail closed.
				return false
			}
			switch n := v.(type) {
			case float64:
				if n != 0 {
					return false
				}
				sawExplicitZero = true
			case string:
				if strings.TrimSpace(n) != "0" {
					return false
				}
				sawExplicitZero = true
			default:
				return false
			}
		}
	}
	if st, ok := obj["status"]; ok {
		s, isStr := st.(string)
		if !isStr {
			return false
		}
		low := strings.ToLower(strings.TrimSpace(s))
		switch low {
		case "ok", "pass", "passed", "success", "succeeded", "0":
			sawExplicitZero = true
		default:
			return false
		}
	}
	if stderr, ok := obj["stderr"].(string); ok {
		if code, found := parseExitCodeFromText(stderr); found && code != 0 {
			return false
		}
	}
	if stdout, ok := obj["stdout"].(string); ok {
		if code, found := parseExitCodeFromText(stdout); found && code != 0 {
			return false
		}
	}
	return sawExplicitZero
}
