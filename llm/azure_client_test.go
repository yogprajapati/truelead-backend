package llm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"google.golang.org/genai"
)

// This suite exists because a prior version of this adapter silently never
// forwarded tool definitions to the underlying API at all — every
// tool-using agent would "work" (build and run without error) while
// actually never being able to call a single tool, degrading to plausible
// but ungrounded/hallucinated output. These tests lock in the fix.

func TestToOpenAITools(t *testing.T) {
	cfg := &genai.GenerateContentConfig{
		Tools: []*genai.Tool{
			{
				FunctionDeclarations: []*genai.FunctionDeclaration{
					{
						Name:        "web_search",
						Description: "Search the web",
						Parameters: &genai.Schema{
							Type: genai.TypeObject,
							Properties: map[string]*genai.Schema{
								"query": {Type: genai.TypeString},
							},
							Required: []string{"query"},
						},
					},
				},
			},
		},
	}

	tools, err := toOpenAITools(cfg)
	if err != nil {
		t.Fatalf("toOpenAITools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}

	raw, err := json.Marshal(tools[0])
	if err != nil {
		t.Fatalf("marshal tool: %v", err)
	}
	body := string(raw)
	for _, want := range []string{`"name":"web_search"`, `"description":"Search the web"`, `"query"`, `"required":["query"]`} {
		if !strings.Contains(body, want) {
			t.Errorf("expected tool JSON to contain %s, got: %s", want, body)
		}
	}
}

func TestToOpenAITools_NilConfig(t *testing.T) {
	tools, err := toOpenAITools(nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tools != nil {
		t.Errorf("expected nil tools for nil config, got %v", tools)
	}
}

func TestContentToMessages_FunctionCall(t *testing.T) {
	content := &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{
			{FunctionCall: &genai.FunctionCall{ID: "call_1", Name: "web_search", Args: map[string]any{"query": "acme corp"}}},
		},
	}

	msgs, err := contentToMessages(content)
	if err != nil {
		t.Fatalf("contentToMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}

	raw, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	body := string(raw)
	for _, want := range []string{`"role":"assistant"`, `"id":"call_1"`, `"name":"web_search"`, `\"query\":\"acme corp\"`} {
		if !strings.Contains(body, want) {
			t.Errorf("expected assistant tool-call message JSON to contain %s, got: %s", want, body)
		}
	}
}

func TestContentToMessages_FunctionResponse(t *testing.T) {
	content := &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{
				ID: "call_1", Name: "web_search",
				Response: map[string]any{"results": []any{"result one"}},
			}},
		},
	}

	msgs, err := contentToMessages(content)
	if err != nil {
		t.Fatalf("contentToMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}

	raw, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	body := string(raw)
	for _, want := range []string{`"role":"tool"`, `"tool_call_id":"call_1"`, `result one`} {
		if !strings.Contains(body, want) {
			t.Errorf("expected tool-response message JSON to contain %s, got: %s", want, body)
		}
	}
}

func TestContentToMessages_PlainText(t *testing.T) {
	userMsgs, err := contentToMessages(&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "hello"}}})
	if err != nil {
		t.Fatalf("contentToMessages (user): %v", err)
	}
	if len(userMsgs) != 1 {
		t.Fatalf("expected 1 user message, got %d", len(userMsgs))
	}
	if raw, _ := json.Marshal(userMsgs[0]); !strings.Contains(string(raw), `"role":"user"`) {
		t.Errorf("expected user role, got: %s", raw)
	}

	modelMsgs, err := contentToMessages(&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "hi there"}}})
	if err != nil {
		t.Fatalf("contentToMessages (model): %v", err)
	}
	if raw, _ := json.Marshal(modelMsgs[0]); !strings.Contains(string(raw), `"role":"assistant"`) {
		t.Errorf("expected assistant role, got: %s", raw)
	}
}

func TestToGenaiContent_WithToolCalls(t *testing.T) {
	msg := openai.ChatCompletionMessage{
		Content: "let me check that",
		ToolCalls: []openai.ChatCompletionMessageToolCallUnion{
			{
				ID: "call_42",
				Function: openai.ChatCompletionMessageFunctionToolCallFunction{
					Name:      "gst_lookup",
					Arguments: `{"gst_number":"24AAHCT9301K1Z7"}`,
				},
			},
		},
	}

	content, err := toGenaiContent(msg)
	if err != nil {
		t.Fatalf("toGenaiContent: %v", err)
	}
	if content.Role != genai.RoleModel {
		t.Errorf("Role = %q, want %q", content.Role, genai.RoleModel)
	}
	if len(content.Parts) != 2 {
		t.Fatalf("expected 2 parts (text + function call), got %d: %+v", len(content.Parts), content.Parts)
	}
	if content.Parts[0].Text != "let me check that" {
		t.Errorf("Parts[0].Text = %q, want text part first", content.Parts[0].Text)
	}
	fc := content.Parts[1].FunctionCall
	if fc == nil {
		t.Fatalf("expected Parts[1] to be a FunctionCall")
	}
	if fc.ID != "call_42" || fc.Name != "gst_lookup" {
		t.Errorf("FunctionCall = %+v, want ID=call_42 Name=gst_lookup", fc)
	}
	if fc.Args["gst_number"] != "24AAHCT9301K1Z7" {
		t.Errorf("FunctionCall.Args = %+v, want gst_number=24AAHCT9301K1Z7", fc.Args)
	}
}

func TestToGenaiContent_TextOnly(t *testing.T) {
	content, err := toGenaiContent(openai.ChatCompletionMessage{Content: "just text, no tools"})
	if err != nil {
		t.Fatalf("toGenaiContent: %v", err)
	}
	if len(content.Parts) != 1 || content.Parts[0].Text != "just text, no tools" {
		t.Errorf("expected a single text part, got: %+v", content.Parts)
	}
}
