package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

const (
	claudeShellMatcher    = "Bash|PowerShell"
	claudePostToolMatcher = "Edit|Write|MultiEdit|NotebookEdit|" + claudeShellMatcher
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

func isClaudeShell(tool string) bool {
	tool = strings.TrimSpace(tool)
	return strings.EqualFold(tool, "Bash") || strings.EqualFold(tool, "PowerShell")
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
		var status toolStatus
		if !status.read(toolObject(raw)) || !status.clean() {
			return nil
		}
		ev := schema.EventV2{EventType: "post_tool_use", Harness: "claude", SessionID: sess, TurnID: strings.TrimSpace(p.TurnID), ToolName: p.ToolName, Cwd: cwd}
		if isWriteTool(p.ToolName) {
			// Managed hooks can receive a plain error string for failed tools.
			if len(p.ToolResponse) != 0 && (!status.read(toolObject(p.ToolResponse)) || !status.clean()) {
				return nil
			}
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
		} else if isClaudeShell(p.ToolName) {
			cmd := foregroundTestCommand(p.ToolInput, "", "command")
			if cmd != "" && isClaudeBashResponseCleanPass(p.ToolResponse, status.code != nil) {
				ev.Command, ev.TestID, ev.TestStatus = cmd, deriveTestID(cmd, ""), "pass"
				queueHookEvent(ctx, h.stateDir, ev)
			}
		}
	case "posttoolusefailure":
		errText := strings.TrimSpace(p.Error)
		if !isClaudeShell(p.ToolName) || p.IsInterrupt || errText == "" {
			return nil
		}
		// Only a direct test run can open a failure -> edit -> pass chain.
		var status toolStatus
		if cmd := foregroundTestCommand(p.ToolInput, "", "command"); cmd != "" && status.read(toolObject(raw)) &&
			(len(p.ToolResponse) == 0 || status.read(toolObject(p.ToolResponse))) {
			if code, ok := status.failureCode(); ok {
				queueHookEvent(ctx, h.stateDir, schema.EventV2{
					EventType: "post_tool_use_failure", Harness: "claude", SessionID: sess, TurnID: strings.TrimSpace(p.TurnID),
					ToolName: p.ToolName, Command: cmd, Cwd: cwd, ExitCode: code,
					TestID: deriveTestID(cmd, errText), TestStatus: "fail", ErrorSummary: extractErrorSummary(errText),
				})
			}
		}
		// Known fixes help with any failing command, including builds and scripts.
		errQuery := strings.TrimSpace(errText + "\n" + extractToolInputField(p.ToolInput, "command"))
		return writeHookAdditionalContext(stdout, "PostToolUseFailure", deliverRecall(ctx, h, sess, "claude-err-"+promptHash(errQuery)[:16], errQuery, true))
	case "stop", "sessionend":
		if !h.worktreeBootstrapped {
			h.gate.startBgSync(h.canonRoot)
		}
	}
	return nil
}

// PostToolUse is a completion signal only with the full foreground shell
// response. Older integrations can also provide an explicit numeric exit code.
func isClaudeBashResponseCleanPass(raw json.RawMessage, hasExplicitTopZero bool) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return hasExplicitTopZero
	}
	fields := toolObject(trimmed)
	var status toolStatus
	if !status.read(fields) || !status.clean() || !cleanTestOutput(fields) {
		return false
	}
	if hasExplicitTopZero || status.code != nil {
		return true
	}
	stdout, _ := fields["stdout"].(string)
	return strings.TrimSpace(stdout) != "" && fields["stderr"] == "" &&
		fields["interrupted"] == false && fields["isImage"] == false
}
