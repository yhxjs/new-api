package oaichat

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAIChatRequestToClaudeMessagesReasoningDisabled(t *testing.T) {
	for _, modelName := range []string{"claude-sonnet-4-thinking", "claude-opus-4-6-high"} {
		t.Run(modelName, func(t *testing.T) {
			maxTokens := uint(256)
			request := dto.GeneralOpenAIRequest{
				Model: modelName, MaxTokens: &maxTokens,
				Messages:  []dto.Message{{Role: "user", Content: "1+1?"}},
				Reasoning: []byte(`{"enabled":false,"max_tokens":2048}`),
			}
			meta := &convmeta.Values{Options: &convmeta.Options{Claude: convmeta.ClaudeOptions{
				ThinkingAdapterEnabled: true, ThinkingAdapterBudgetTokensPercentage: 0.8,
			}}}

			converted, err := OpenAIChatRequestToClaudeMessages(context.Background(), meta, request)

			require.NoError(t, err)
			require.NotNil(t, converted.Thinking)
			assert.Equal(t, "disabled", converted.Thinking.Type)
			assert.Nil(t, converted.Thinking.BudgetTokens)
			assert.Empty(t, converted.OutputConfig)
			assert.Equal(t, &maxTokens, converted.MaxTokens)
			assert.Nil(t, converted.Temperature)
		})
	}
}

func TestOpenAIChatRequestToClaudeMessagesReasoningBudgetWithoutEnabled(t *testing.T) {
	maxTokens := uint(2304)
	converted, err := OpenAIChatRequestToClaudeMessages(context.Background(), nil, dto.GeneralOpenAIRequest{
		Model: "claude-sonnet-4", MaxTokens: &maxTokens,
		Messages:  []dto.Message{{Role: "user", Content: "1+1?"}},
		Reasoning: []byte(`{"max_tokens":2048}`),
	})
	require.NoError(t, err)
	require.NotNil(t, converted.Thinking)
	assert.Equal(t, "enabled", converted.Thinking.Type)
	require.NotNil(t, converted.Thinking.BudgetTokens)
	assert.Equal(t, 2048, *converted.Thinking.BudgetTokens)
}

func TestOpenAIChatRequestToClaudeMessagesPreservesExplicitZeroValues(t *testing.T) {
	for _, maxTokensFields := range []string{`"max_tokens":0`, `"max_tokens":64,"max_completion_tokens":0`} {
		t.Run(maxTokensFields, func(t *testing.T) {
			var request dto.GeneralOpenAIRequest
			require.NoError(t, kitutil.Unmarshal([]byte(`{"model":"claude-test",`+maxTokensFields+`,"stream":false,"temperature":0,"top_p":0,"top_k":0,"messages":[{"role":"user","content":"hello"}]}`), &request))
			meta := &convmeta.Values{Options: &convmeta.Options{Claude: convmeta.ClaudeOptions{
				DefaultMaxTokens: func(string) int { return 128 },
			}}}

			converted, err := OpenAIChatRequestToClaudeMessages(context.Background(), meta, request)

			require.NoError(t, err)
			payload, err := kitutil.Marshal(converted)
			require.NoError(t, err)
			assert.JSONEq(t, `{"model":"claude-test","max_tokens":0,"stream":false,"temperature":0,"top_p":0,"top_k":0,"messages":[{"role":"user","content":"hello"}]}`, string(payload))
		})
	}
}

func TestOpenAIChatRequestToClaudeMessagesAdaptiveReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		model, reasoning, wantType, wantEffort string
		wantBudget                             *int
	}{
		{"claude-opus-4-7-high", `{"effort":"low"}`, "adaptive", "low", nil},
		{"anthropic.claude-opus-4-7", `{"effort":"medium"}`, "adaptive", "medium", nil},
		{"us.anthropic.claude-opus-4-8", `{"effort":"high"}`, "adaptive", "high", nil},
		{"claude-opus-4-6-high", `{"effort":"low"}`, "adaptive", "low", nil},
		{"claude-opus-4-7-high", `{"enabled":false,"effort":"low"}`, "disabled", "", nil},
		{"claude-sonnet-4", `{"effort":"low"}`, "enabled", "", kitutil.GetPointer(1024)},
		{"claude-sonnet-4", `{"effort":"low","max_tokens":2048}`, "enabled", "", kitutil.GetPointer(2048)},
	} {
		t.Run(tc.model+"/"+tc.reasoning, func(t *testing.T) {
			maxTokens := uint(4352)
			converted, err := OpenAIChatRequestToClaudeMessages(context.Background(), nil, dto.GeneralOpenAIRequest{
				Model: tc.model, MaxTokens: &maxTokens, Reasoning: []byte(tc.reasoning),
				Messages: []dto.Message{{Role: "user", Content: "1+1?"}},
			})
			require.NoError(t, err)
			if tc.wantType == "" {
				assert.Nil(t, converted.Thinking)
			} else {
				require.NotNil(t, converted.Thinking)
				assert.Equal(t, tc.wantType, converted.Thinking.Type)
				assert.Equal(t, tc.wantBudget, converted.Thinking.BudgetTokens)
			}
			var outputConfig struct {
				Effort string `json:"effort"`
			}
			if len(converted.OutputConfig) > 0 {
				require.NoError(t, kitutil.Unmarshal(converted.OutputConfig, &outputConfig))
			}
			assert.Equal(t, tc.wantEffort, outputConfig.Effort)
			assert.Equal(t, tc.model, converted.Model)
			if tc.wantType == "adaptive" && tc.model != "claude-opus-4-6-high" {
				assert.Equal(t, "summarized", converted.Thinking.Display)
				assert.Nil(t, converted.Temperature)
				assert.Nil(t, converted.TopP)
				assert.Nil(t, converted.TopK)
			}
		})
	}
}

func TestOpenAIChatRequestToClaudeMessagesReasoningDisabledPreservesSamplingRestrictions(t *testing.T) {
	maxTokens, temperature, topP, topK := uint(256), 0.0, 0.5, 20
	converted, err := OpenAIChatRequestToClaudeMessages(context.Background(), nil, dto.GeneralOpenAIRequest{
		Model: "claude-opus-4-7-high", MaxTokens: &maxTokens,
		Temperature: &temperature, TopP: &topP, TopK: &topK,
		Messages:  []dto.Message{{Role: "user", Content: "1+1?"}},
		Reasoning: []byte(`{"enabled":false}`),
	})
	require.NoError(t, err)
	require.NotNil(t, converted.Thinking)
	assert.Equal(t, "disabled", converted.Thinking.Type)
	assert.Nil(t, converted.Temperature)
	assert.Nil(t, converted.TopP)
	assert.Nil(t, converted.TopK)
}

func TestOpenAIChatRequestToClaudeMessagesStopSequences(t *testing.T) {
	tests := []struct {
		name string
		stop any
		want []string
	}{
		{name: "string", stop: "END", want: []string{"END"}},
		{name: "empty string", stop: "", want: []string{""}},
		{name: "string slice", stop: []string{"END", ""}, want: []string{"END", ""}},
		{name: "mixed slice", stop: []any{"END", 1, nil, "", "STOP"}, want: []string{"END", "", "STOP"}},
		{name: "non-string slice", stop: []any{1, nil}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			maxTokens := uint(16)
			got, err := OpenAIChatRequestToClaudeMessages(context.Background(), nil, dto.GeneralOpenAIRequest{
				Model:     "claude-test",
				MaxTokens: &maxTokens,
				Messages:  []dto.Message{{Role: "user", Content: "hello"}},
				Stop:      tt.stop,
			})
			require.NoError(t, err)
			require.NotNil(t, got)
			if len(tt.want) == 0 {
				assert.Empty(t, got.StopSequences)
				return
			}
			assert.Equal(t, tt.want, got.StopSequences)
		})
	}
}

func TestOpenAIChatRequestToClaudeMessagesNormalizesToolInputSchema(t *testing.T) {
	tests := []struct {
		name       string
		parameters json.RawMessage
		wantSchema map[string]any
	}{
		{
			name:       "omitted parameters",
			parameters: nil,
			wantSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			name:       "missing type and properties",
			parameters: json.RawMessage(`{"additionalProperties":false}`),
			wantSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			name:       "non-string type",
			parameters: json.RawMessage(`{"type":123,"properties":{}}`),
			wantSchema: map[string]any{
				"type":       123,
				"properties": map[string]any{},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			maxTokens := uint(1024)
			got, err := OpenAIChatRequestToClaudeMessages(context.Background(), nil, dto.GeneralOpenAIRequest{
				Model:     "claude-test",
				MaxTokens: &maxTokens,
				Messages: []dto.Message{
					{Role: "user", Content: "Call the tool."},
				},
				Tools: []dto.ToolCallRequest{
					{
						Type: "function",
						Function: dto.FunctionRequest{
							Name:        "get_current_time",
							Description: "Get the current time",
							Parameters:  tt.parameters,
						},
					},
				},
			})

			require.NoError(t, err)
			tools, ok := got.Tools.([]any)
			require.True(t, ok)
			require.Len(t, tools, 1)
			tool, ok := tools[0].(*dto.Tool)
			require.True(t, ok)
			assert.Equal(t, "get_current_time", tool.Name)
			wantSchema, err := kitutil.Marshal(tt.wantSchema)
			require.NoError(t, err)
			assert.JSONEq(t, string(wantSchema), string(tool.InputSchema))
		})
	}
}

func TestOpenAIChatRequestToClaudeMessagesMergesAdjacentAssistantToolCalls(t *testing.T) {
	toolCall := func(id string) []dto.ToolCallRequest {
		return []dto.ToolCallRequest{{
			ID:       id,
			Type:     "function",
			Function: dto.FunctionRequest{Name: "lookup_" + id, Arguments: `{"q":"` + id + `"}`},
		}}
	}
	assistant := func(content any, toolCalls []dto.ToolCallRequest) dto.Message {
		message := dto.Message{Role: "assistant", Content: content}
		if toolCalls != nil {
			message.SetToolCalls(toolCalls)
		}
		return message
	}

	tests := []struct {
		name         string
		messages     []dto.Message
		wantTexts    []string
		wantToolUses []string
	}{
		{
			name: "both assistants have tool calls",
			messages: []dto.Message{
				{Role: "user", Content: "Look up a and b."},
				assistant("", toolCall("call_a")),
				assistant("", toolCall("call_b")),
				{Role: "tool", ToolCallId: "call_a", Content: "result a"},
				{Role: "tool", ToolCallId: "call_b", Content: "result b"},
			},
			wantTexts:    []string{"..."},
			wantToolUses: []string{"call_a", "call_b"},
		},
		{
			name: "tool calls followed by plain text",
			messages: []dto.Message{
				{Role: "user", Content: "Look up a."},
				assistant(nil, toolCall("call_a")),
				assistant("Checking a.", nil),
				{Role: "tool", ToolCallId: "call_a", Content: "result a"},
			},
			wantTexts:    []string{"Checking a."},
			wantToolUses: []string{"call_a"},
		},
		{
			name: "literal ellipsis with tool calls is preserved",
			messages: []dto.Message{
				{Role: "user", Content: "Look up a and b."},
				assistant("...", toolCall("call_a")),
				assistant("Checking b.", toolCall("call_b")),
				{Role: "tool", ToolCallId: "call_a", Content: "result a"},
				{Role: "tool", ToolCallId: "call_b", Content: "result b"},
			},
			wantTexts:    []string{"... Checking b."},
			wantToolUses: []string{"call_a", "call_b"},
		},
		{
			name: "literal ellipsis replacing a placeholder survives the next merge",
			messages: []dto.Message{
				{Role: "user", Content: "Look up a."},
				assistant(nil, toolCall("call_a")),
				assistant("...", nil),
				assistant("Checking a.", nil),
				{Role: "tool", ToolCallId: "call_a", Content: "result a"},
			},
			wantTexts:    []string{"... Checking a."},
			wantToolUses: []string{"call_a"},
		},
		{
			name: "literal ellipsis before tool calls survives repeated merges",
			messages: []dto.Message{
				{Role: "user", Content: "Look up a."},
				assistant("...", nil),
				assistant("", toolCall("call_a")),
				assistant("Checking a.", nil),
				{Role: "tool", ToolCallId: "call_a", Content: "result a"},
			},
			wantTexts:    []string{"... Checking a."},
			wantToolUses: []string{"call_a"},
		},
		{
			name: "three tool-only assistants keep one placeholder",
			messages: []dto.Message{
				{Role: "user", Content: "Look up a, b and c."},
				assistant(nil, toolCall("call_a")),
				assistant("", toolCall("call_b")),
				assistant("", toolCall("call_c")),
				{Role: "tool", ToolCallId: "call_a", Content: "result a"},
				{Role: "tool", ToolCallId: "call_b", Content: "result b"},
				{Role: "tool", ToolCallId: "call_c", Content: "result c"},
			},
			wantTexts:    []string{"..."},
			wantToolUses: []string{"call_a", "call_b", "call_c"},
		},
		{
			name: "both assistants are plain text",
			messages: []dto.Message{
				{Role: "user", Content: "Hello."},
				assistant("First.", nil),
				assistant("Second.", nil),
			},
			wantTexts: []string{"First. Second."},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			maxTokens := uint(1024)
			got, err := OpenAIChatRequestToClaudeMessages(context.Background(), nil, dto.GeneralOpenAIRequest{
				Model:     "claude-test",
				MaxTokens: &maxTokens,
				Messages:  tt.messages,
			})
			require.NoError(t, err)

			var wantToolResults []dto.ClaudeMediaMessage
			for _, message := range tt.messages {
				if message.Role == "tool" {
					wantToolResults = append(wantToolResults, dto.ClaudeMediaMessage{
						Type:      "tool_result",
						ToolUseId: message.ToolCallId,
						Content:   message.Content,
					})
				}
			}
			if len(wantToolResults) > 0 {
				require.Len(t, got.Messages, 3)
				assert.Equal(t, "user", got.Messages[2].Role)
				assert.Equal(t, wantToolResults, got.Messages[2].Content)
			} else {
				require.Len(t, got.Messages, 2)
			}
			assert.Equal(t, "assistant", got.Messages[1].Role)

			var texts, toolUses []string
			switch content := got.Messages[1].Content.(type) {
			case string:
				texts = append(texts, content)
			case []dto.ClaudeMediaMessage:
				for _, block := range content {
					switch block.Type {
					case "text":
						texts = append(texts, block.GetText())
					case "tool_use":
						toolUses = append(toolUses, block.Id)
						assert.Equal(t, "lookup_"+block.Id, block.Name)
						assert.Equal(t, map[string]any{"q": block.Id}, block.Input)
					}
				}
			default:
				require.Failf(t, "unexpected assistant content type", "%T", content)
			}
			assert.Equal(t, tt.wantTexts, texts)
			assert.Equal(t, tt.wantToolUses, toolUses)
		})
	}
}
