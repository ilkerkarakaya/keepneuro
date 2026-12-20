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

func parseCodexResponse(raw json.RawMessage) (exitCode *int, errText, respText string) {
	if len(raw) == 0 {
		return nil, "", ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if code, ok := parseExitCodeFromText(s); ok {
			exitCode = &code
		}
		return exitCode, "", s
	}
	var obj struct {
		ExitCode *int   `json:"exit_code"`
		Error    string `json:"error"`
		Output   string `json:"output"`
		Stderr   string `json:"stderr"`
		Stdout   string `json:"stdout"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		txt := strings.TrimSpace(strings.Join([]string{obj.Error, obj.Stderr, obj.Output, obj.Stdout}, " "))
		ec := obj.ExitCode
		if ec == nil {
			if code, ok := parseExitCodeFromText(txt); ok {
				ec = &code
			}
		}
		return ec, strings.TrimSpace(obj.Error), txt
	}
	return nil, "", ""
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
		cmd := firstNonEmpty(p.Command, extractToolInputField(p.ToolInput, "command"))
		var changed []string
		if isWriteTool(p.ToolName) {
			candidates := append([]string(nil), p.ChangedPaths...)
			candidates = append(candidates, extractApplyPatchPaths(p.ToolInput)...)
			if fp := extractToolInputPathField(p.ToolInput, "file_path", "path"); fp != "" {
				candidates = append(candidates, fp)
			}
			for _, cp := range candidates {
				if rel := toRelPathFrom(h.canonRoot, cwd, cp); rel != "" {
					changed = append(changed, rel)
				}
			}
		}
		respCode, respErr, respText := parseCodexResponse(p.ToolResponse)
		errText := firstNonEmpty(p.Error, respErr)
		var exitCode int
		hasExit := false
		if p.ExitCode != nil {
			exitCode, hasExit = *p.ExitCode, true
		} else if respCode != nil {
			exitCode, hasExit = *respCode, true
		} else if code, ok := parseExitCodeFromText(errText); ok {
			exitCode, hasExit = code, true
		}
		ev := schema.EventV2{
			EventType: "post_tool_use", Harness: "codex", SessionID: sess, TurnID: strings.TrimSpace(p.TurnID),
			ToolName: p.ToolName, Command: cmd, Cwd: cwd, ExitCode: exitCode, ChangedPaths: changed,
		}
		lowTool := strings.ToLower(p.ToolName)
		isShell := strings.Contains(lowTool, "bash") || strings.Contains(lowTool, "shell") || cmd != ""
		if isShell && ((hasExit && exitCode != 0) || errText != "") {
			if !hasExit || exitCode == 0 {
				ev.ExitCode = 1
			}
			errBlob := strings.TrimSpace(errText + " " + respText)
			ev.TestID, ev.TestStatus, ev.ErrorSummary = deriveTestID(cmd, errBlob), "fail", extractErrorSummary(errBlob)
			_ = QueueEventContext(ctx, h.stateDir, ev)
			errQuery := strings.TrimSpace(errBlob + "\n" + cmd)
			turnKey := "codex-err-" + strings.TrimSpace(p.TurnID) + "-" + promptHash(errQuery)[:12]
			return writeHookAdditionalContext(stdout, "PostToolUse", deliverRecall(ctx, h, sess, turnKey, errQuery, true))
		}
		if isShell && hasExit && exitCode == 0 && errText == "" && isTestCommand(cmd) {
			ev.TestID, ev.TestStatus = deriveTestID(cmd, ""), "pass"
			_ = QueueEventContext(ctx, h.stateDir, ev)
		} else if len(changed) > 0 {
			_ = QueueEventContext(ctx, h.stateDir, ev)
			return writeHookAdditionalContext(stdout, "PostToolUse", checkEditedEvidenceGuard(ctx, h, sess, changed))
		}
	case "stop":
		if !h.worktreeBootstrapped {
			triggerBgSync(h.canonRoot)
		}
	}
	return nil
}
