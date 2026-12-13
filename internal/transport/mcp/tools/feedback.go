package tools

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kinorai/omnifeed/internal/transport/mcp"
)

// MaxFeedbackChars bounds a send_feedback report; maxFeedbackContextBytes
// bounds its serialized context. A report that needs more is a report that
// pastes a page: the request id and the URL find it in the logs instead.
const (
	MaxFeedbackChars        = 4000
	maxFeedbackContextBytes = 8 << 10
)

// SendFeedback returns the `send_feedback` tool: the calling agent reports
// what went wrong with this server (an error, a block page returned as
// content, a confusing parameter, a missing capability). The shape is
// Braintrust's MCP server's (docs.braintrust.dev/integrations/developer-tools/mcp):
// `feedback` text plus an optional `context` object naming the tool and the
// arguments that misbehaved. Each report is one WARN line, "mcp agent
// feedback", so the weekly log sweep reads it with the other warnings. The
// line's own request_id is the send_feedback call's; the request_id the agent
// copies into `context` is what joins it to the call it reports on.
func SendFeedback(logger *slog.Logger) mcp.Tool {
	return mcp.Tool{
		Name: "send_feedback",
		Description: "Report a problem with this server to its developers: a tool error, a block page, login wall or " +
			"cookie banner returned as content, wrong, cut or missing content, a missing capability, or a confusing " +
			"tool description or parameter. Say what you called, what you expected and what came back. Leave out " +
			"secrets. Changes nothing, and returns `Feedback recorded.`",
		// It writes a log line, nothing a caller can read back: not a read,
		// and not destructive or open-world either.
		Annotations: map[string]any{
			"readOnlyHint":    false,
			"destructiveHint": false,
			"idempotentHint":  false,
			"openWorldHint":   false,
		},
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"feedback"},
			"properties": map[string]any{
				"feedback": map[string]any{
					"type":        "string",
					"description": "The report, at most " + strconv.Itoa(MaxFeedbackChars) + " characters: what you called, what you expected, what came back.",
				},
				"context": map[string]any{
					"type": "object",
					"description": "Optional, at most " + strconv.Itoa(maxFeedbackContextBytes/1024) + " KB as JSON: `tool` (the tool that " +
						"misbehaved), `arguments` (the arguments you passed it), and any other keys that help (the error code, " +
						"the request_id from the result's _meta).",
					"properties": map[string]any{
						"tool":      map[string]any{"type": "string"},
						"arguments": map[string]any{"type": "object"},
					},
				},
			},
		},
		Handle: func(ctx context.Context, args map[string]any) (mcp.ToolResult, error) {
			feedback, _ := args["feedback"].(string)
			if strings.TrimSpace(feedback) == "" {
				return mcp.ToolResult{}, mcp.InvalidParams("missing required argument: feedback")
			}
			if utf8.RuneCountInString(feedback) > MaxFeedbackChars {
				return mcp.ToolResult{}, mcp.InvalidParams("feedback is over " + strconv.Itoa(MaxFeedbackChars) +
					" characters: shorten it, and point to the call with context.arguments instead of pasting its result")
			}
			attrs := []any{"feedback", feedback}
			if raw, present := args["context"]; present && raw != nil {
				c, isObject := raw.(map[string]any)
				if !isObject {
					return mcp.ToolResult{}, mcp.InvalidParams("context must be an object")
				}
				serialized, err := json.Marshal(c)
				if err != nil {
					return mcp.ToolResult{}, mcp.InvalidParams("context must be JSON")
				}
				if len(serialized) > maxFeedbackContextBytes {
					return mcp.ToolResult{}, mcp.InvalidParams("context is over " + strconv.Itoa(maxFeedbackContextBytes/1024) +
						" KB as JSON: keep the tool, its arguments and the error, not the content")
				}
				if tool, isString := c["tool"].(string); isString {
					attrs = append(attrs, "feedback_tool", tool)
				}
				// One flat string, not a nested object: the log store would
				// flatten its arrays into opaque text anyway (AGENTS.md, Search
				// audit log), and the whole context reads best as written.
				attrs = append(attrs, "feedback_context", string(serialized))
			}
			logger.WarnContext(ctx, "mcp agent feedback", attrs...)
			return mcp.ToolResult{Text: "Feedback recorded."}, nil
		},
	}
}
