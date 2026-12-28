package export

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lotekrelay/icebath-server/v2/internal/git"
	sessionsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/sessions/v1"
)

// traceVersion identifies the agent in exported trace records.
const traceVersion = "icebath-agent"

// gitBranch returns the current Git branch for dir, or "" outside a Git repository.
func gitBranch(dir string) string {
	if dir == "" {
		return ""
	}
	branch, _ := git.Output(context.Background(), dir, nil, 3*time.Second, "rev-parse", "--abbrev-ref", "HEAD")
	return branch
}

// Trace encodes t as Claude Code JSONL, the format agent trace viewers read,
// applying mask to message and argument strings when non-nil.
func Trace(t *sessionsv1.Transcript, mask func(text string) string) ([]byte, error) {
	s := t.GetSession()
	scrub := func(text string) string {
		if mask != nil {
			return mask(text)
		}
		return text
	}
	branch := cmp.Or(s.GetGitBranch(), gitBranch(s.GetDirectory()))
	var b bytes.Buffer
	var parent any
	for _, m := range t.GetMessages() {
		if m.GetRole() == sessionsv1.Role_ROLE_SYSTEM || m.GetCompacted() {
			continue
		}
		kind, body := "user", map[string]any{}
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			kind = "assistant"
			var content []map[string]any
			if text := scrub(m.GetText()); text != "" {
				content = append(content, map[string]any{"type": "text", "text": text})
			}
			for _, call := range m.GetToolCalls() {
				input := map[string]any{}
				arguments := scrub(call.GetArguments())
				if strings.TrimSpace(arguments) != "" {
					if err := json.Unmarshal([]byte(arguments), &input); err != nil {
						if mask != nil && strings.TrimSpace(call.GetArguments()) != "" && json.Valid([]byte(call.GetArguments())) {
							return nil, errors.New("Trace export aborted because secret redaction failed.")
						}
						input = map[string]any{"_raw": arguments}
					}
				}
				id := call.GetId()
				if id == "" {
					id = "toolu_" + hex.EncodeToString([]byte(uuid.NewString()))[:16]
				}
				content = append(content, map[string]any{"type": "tool_use", "id": id, "name": cmp.Or(call.GetName(), "tool"), "input": input})
			}
			if len(content) == 0 {
				content = []map[string]any{{"type": "text", "text": ""}}
			}
			body = map[string]any{"role": "assistant", "model": cmp.Or(s.GetModel(), "unknown"), "content": content}
		case sessionsv1.Role_ROLE_TOOL:
			body = map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result",
				"tool_use_id": cmp.Or(m.GetToolCallId(), cmp.Or(m.GetToolName(), "tool")), "content": scrub(m.GetText())}}}
		default:
			var content any = scrub(m.GetText())
			if len(m.GetMedia()) > 0 {
				blocks := []map[string]any{{"type": "text", "text": scrub(m.GetText())}}
				for range m.GetMedia() {
					blocks = append(blocks, map[string]any{"type": "text", "text": "[image omitted]"})
				}
				content = blocks
			}
			body = map[string]any{"role": "user", "content": content}
		}
		at := time.Now()
		if m.GetTime() != nil {
			at = m.GetTime().AsTime()
		}
		id := uuid.NewString()
		line, err := encode(map[string]any{"parentUuid": parent, "isSidechain": false, "userType": "external", "cwd": s.GetDirectory(),
			"sessionId": s.GetId(), "version": traceVersion, "gitBranch": branch, "uuid": id, "timestamp": at.UTC().Format("2006-01-02T15:04:05.000Z"),
			"type": kind, "message": body})
		if err != nil {
			return nil, err
		}
		b.Write(line)
		b.WriteByte('\n')
		parent = id
	}
	return b.Bytes(), nil
}
