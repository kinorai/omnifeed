package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/kinorai/omnifeed/internal/transport/mcp"
)

// feedbackLog runs send_feedback with args against a JSON logger and returns
// the result, the lines written, and the error.
func feedbackLog(t *testing.T, args map[string]any) (mcp.ToolResult, []map[string]any, error) {
	t.Helper()
	var buf bytes.Buffer
	tool := SendFeedback(slog.New(slog.NewJSONHandler(&buf, nil)))
	res, err := tool.Handle(context.Background(), args)
	var lines []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if jsonErr := json.Unmarshal([]byte(line), &m); jsonErr != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		lines = append(lines, m)
	}
	return res, lines, err
}

// A report is one WARN line carrying the text, the tool it names and the
// whole context as one flat string; the agent reads "Feedback recorded.".
func TestSendFeedback_LogsOneWarnLine(t *testing.T) {
	res, lines, err := feedbackLog(t, map[string]any{
		"feedback": "fetch_url returned X's cookie banner as the post",
		"context": map[string]any{
			"tool":      "fetch_url",
			"arguments": map[string]any{"url": "https://x.com/a/status/1"},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Text != "Feedback recorded." {
		t.Errorf("text: got %q", res.Text)
	}
	if len(lines) != 1 {
		t.Fatalf("got %d log lines, want 1", len(lines))
	}
	line := lines[0]
	if line["level"] != "WARN" || line["msg"] != "mcp agent feedback" {
		t.Errorf("level/msg: got %v / %v", line["level"], line["msg"])
	}
	if line["feedback"] != "fetch_url returned X's cookie banner as the post" {
		t.Errorf("feedback: got %v", line["feedback"])
	}
	if line["feedback_tool"] != "fetch_url" {
		t.Errorf("feedback_tool: got %v", line["feedback_tool"])
	}
	ctx, isString := line["feedback_context"].(string)
	if !isString || !strings.Contains(ctx, `"url":"https://x.com/a/status/1"`) {
		t.Errorf("feedback_context: got %v", line["feedback_context"])
	}
}

func TestSendFeedback_RefusesBadInput(t *testing.T) {
	cases := map[string]map[string]any{
		"missing feedback":    {},
		"empty feedback":      {"feedback": ""},
		"blank feedback":      {"feedback": " \n\t"},
		"feedback too long":   {"feedback": strings.Repeat("a", MaxFeedbackChars+1)},
		"context not object":  {"feedback": "x", "context": "fetch_url"},
		"context over 8 KB":   {"feedback": "x", "context": map[string]any{"page": strings.Repeat("a", maxFeedbackContextBytes)}},
		"feedback not string": {"feedback": 42},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			_, lines, err := feedbackLog(t, args)
			if _, isParamErr := errors.AsType[mcp.ParamError](err); !isParamErr {
				t.Errorf("got %v, want a ParamError", err)
			}
			if len(lines) != 0 {
				t.Errorf("a refused report must log nothing, got %v", lines)
			}
		})
	}
}

// A report at exactly the cap passes: the limit the description states is
// the limit enforced.
func TestSendFeedback_AcceptsAtCap(t *testing.T) {
	if _, _, err := feedbackLog(t, map[string]any{"feedback": strings.Repeat("é", MaxFeedbackChars)}); err != nil {
		t.Errorf("a report of %d characters must pass: %v", MaxFeedbackChars, err)
	}
}

func TestSendFeedback_Annotations(t *testing.T) {
	tool := SendFeedback(slog.Default())
	for _, hint := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
		if tool.Annotations[hint] != false {
			t.Errorf("%s: got %v, want false", hint, tool.Annotations[hint])
		}
	}
}
