package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/ilkerkarakaya/keepneuro/internal/schema"
)

type codexPayload struct {
	SessionID    string          `json:"session_id"`
	TurnID       string          `json:"turn_id"`
	Prompt       string          `json:"prompt"`
	Cwd          string          `json:"cwd"`
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse json.RawMessage `json:"tool_response"`
	Command      string          `json:"command"`
	ExitCode     *int            `json:"exit_code"`
	Error        string          `json:"error"`
	ChangedPaths []string        `json:"changed_paths"`
}

func handleCodexHook(ctx context.Context, h hookCtx, event string, raw []byte, stdout io.Writer) error {
	var p codexPayload
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil
		}
	}
	sess, cwd := firstNonEmpty(p.SessionID, "codex-default"), firstNonEmpty(h.eventCwd, p.Cwd, h.canonRoot)
	switch normEventName(event) {
	case "userpromptsubmit":
		if strings.TrimSpace(p.Prompt) == "" {
			return nil
		}
		queueRuleIfPresent(ctx, h, "codex", sess, p.TurnID, cwd, p.Prompt)
		turnKey := firstNonEmpty(p.TurnID, "codex-"+promptHash(p.Prompt)[:16])
		return writeHookAdditionalContext(stdout, "UserPromptSubmit", deliverRecall(ctx, h, sess, turnKey, p.Prompt, false))
	case "posttooluse":
		var status toolStatus
		if !status.read(toolObject(raw)) {
			return nil
		}
		var response map[string]any
		var text string
		if len(p.ToolResponse) != 0 && json.Unmarshal(p.ToolResponse, &text) != nil {
			response = toolObject(p.ToolResponse)
			if !status.read(response) {
				return nil
			}
		}
		ev := schema.EventV2{
			EventType: "post_tool_use", Harness: "codex", SessionID: sess, TurnID: strings.TrimSpace(p.TurnID),
			ToolName: p.ToolName, Cwd: cwd,
		}
		if isWriteTool(p.ToolName) {
			if !status.clean() {
				return nil
			}
			candidates := append([]string(nil), p.ChangedPaths...)
			candidates = append(candidates, extractApplyPatchPaths(p.ToolName, p.ToolInput)...)
			if fp := extractToolInputPathField(p.ToolInput, "file_path", "path"); fp != "" {
				candidates = append(candidates, fp)
			}
			seen := map[string]bool{}
			for _, cp := range candidates {
				if rel := toRelPathFrom(h.canonRoot, cwd, cp); rel != "" && !seen[rel] {
					seen[rel] = true
					ev.ChangedPaths = append(ev.ChangedPaths, rel)
				}
			}
			if len(ev.ChangedPaths) > 0 {
				queueHookEvent(ctx, h.stateDir, ev)
				return writeHookAdditionalContext(stdout, "PostToolUse", checkEditedEvidenceGuard(ctx, h, sess, ev.ChangedPaths))
			}
			return nil
		}
		if !strings.EqualFold(strings.TrimSpace(p.ToolName), "Bash") {
			return nil
		}
		cmd := foregroundTestCommand(p.ToolInput, p.Command, "command")
		// Codex sends model-facing output even for nonzero Bash exits.
		// Preserve the legacy failure envelope, never infer a pass from text.
		if strings.HasPrefix(text, "Command failed with Exit code ") {
			if code, ok := parseExitCodeFromText(text); !ok || code == 0 {
				return nil
			}
			status.errText = text
		}
		if status.clean() {
			if cmd != "" && status.code != nil && (len(p.ToolResponse) == 0 || response != nil) && cleanTestOutput(response) {
				ev.Command, ev.TestID, ev.TestStatus = cmd, deriveTestID(cmd, ""), "pass"
				queueHookEvent(ctx, h.stateDir, ev)
			}
			return nil
		}
		code, ok := status.failureCode()
		if !ok {
			return nil
		}
		if response != nil {
			stderr, _ := response["stderr"].(string)
			output, _ := response["output"].(string)
			stdout, _ := response["stdout"].(string)
			text = strings.Join([]string{stderr, output, stdout}, " ")
		}
		errBlob := strings.TrimSpace(status.errText + " " + text)
		if cmd != "" {
			ev.Command, ev.ExitCode, ev.TestID, ev.TestStatus = cmd, code, deriveTestID(cmd, errBlob), "fail"
			ev.ErrorSummary = extractErrorSummary(errBlob)
			queueHookEvent(ctx, h.stateDir, ev)
		}
		// Known fixes help with any failing command, not only with tests.
		errQuery := strings.TrimSpace(errBlob + "\n" + firstNonEmpty(extractToolInputField(p.ToolInput, "command"), p.Command))
		turnKey := "codex-err-" + strings.TrimSpace(p.TurnID) + "-" + promptHash(errQuery)[:12]
		return writeHookAdditionalContext(stdout, "PostToolUse", deliverRecall(ctx, h, sess, turnKey, errQuery, true))
	case "stop":
		if !h.worktreeBootstrapped {
			h.gate.startBgSync(h.canonRoot)
		}
	}
	return nil
}
