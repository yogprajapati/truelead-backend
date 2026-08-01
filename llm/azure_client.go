// Package llm adapts external LLM providers to ADK-Go 2.0's model.LLM
// interface.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/azure"
	"github.com/openai/openai-go/v3/shared"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/yogprajapati/sales-agentic/config"
)

// AzureModel adapts an Azure OpenAI chat completion deployment to ADK-Go's
// model.LLM interface, which is shaped around Gemini's genai.Content types
// (there is no built-in OpenAI/Azure implementation in ADK-Go 2.0).
//
// This supports text generation and function/tool calling (required for
// every agent in this system that uses tools), but is single-shot
// (non-streaming): the `stream` parameter on GenerateContent is accepted
// for interface compatibility but always produces exactly one complete
// response. Non-text, non-function-call parts (images, audio) are
// deferred until an agent in this system actually needs them.
type AzureModel struct {
	client         openai.Client
	deployment     string
	requestTimeout time.Duration
}

// NewAzureModel builds an AzureModel for a specific Azure OpenAI deployment
// (e.g. "gpt-4o-mini" or "gpt-4o"). Construction fails fast if the
// endpoint, API key, or deployment name are missing.
func NewAzureModel(cfg config.Azure, deployment string) (*AzureModel, error) {
	if cfg.Endpoint == "" || cfg.APIKey == "" {
		return nil, fmt.Errorf("azure model %q: endpoint and API key are required", deployment)
	}
	if deployment == "" {
		return nil, fmt.Errorf("azure model: deployment name is required")
	}

	client := openai.NewClient(
		azure.WithEndpoint(cfg.Endpoint, cfg.APIVersion),
		azure.WithAPIKey(cfg.APIKey),
	)
	return &AzureModel{
		client:         client,
		deployment:     deployment,
		requestTimeout: cfg.RequestTimeout,
	}, nil
}

// Name implements model.LLM.
func (m *AzureModel) Name() string {
	return m.deployment
}

// GenerateContent implements model.LLM by translating the Gemini-shaped
// request (including any tool declarations in Config.Tools) into an Azure
// OpenAI chat completion call, and translating the result — including any
// tool calls the model wants to make — back.
func (m *AzureModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		messages, err := toOpenAIMessages(req)
		if err != nil {
			yield(nil, fmt.Errorf("azure model %q: %w", m.deployment, err))
			return
		}
		tools, err := toOpenAITools(req.Config)
		if err != nil {
			yield(nil, fmt.Errorf("azure model %q: %w", m.deployment, err))
			return
		}

		callCtx := ctx
		if m.requestTimeout > 0 {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, m.requestTimeout)
			defer cancel()
		}

		params := openai.ChatCompletionNewParams{
			Model:    m.deployment,
			Messages: messages,
		}
		if len(tools) > 0 {
			params.Tools = tools
		}
		if req.Config != nil {
			if req.Config.Temperature != nil {
				params.Temperature = openai.Float(float64(*req.Config.Temperature))
			}
			if req.Config.MaxOutputTokens > 0 {
				params.MaxCompletionTokens = openai.Int(int64(req.Config.MaxOutputTokens))
			}
		}

		resp, err := m.client.Chat.Completions.New(callCtx, params)
		if err != nil {
			yield(nil, fmt.Errorf("azure model %q: chat completion: %w", m.deployment, err))
			return
		}
		if len(resp.Choices) == 0 {
			yield(nil, fmt.Errorf("azure model %q: no choices returned", m.deployment))
			return
		}

		choice := resp.Choices[0]
		content, err := toGenaiContent(choice.Message)
		if err != nil {
			yield(nil, fmt.Errorf("azure model %q: %w", m.deployment, err))
			return
		}
		yield(&model.LLMResponse{
			Content:      content,
			FinishReason: toGenaiFinishReason(choice.FinishReason),
			ModelVersion: resp.Model,
			TurnComplete: true,
		}, nil)
	}
}

// toOpenAITools flattens every FunctionDeclaration across cfg.Tools into
// OpenAI function-tool definitions. A FunctionDeclaration's Parameters
// (*genai.Schema) is converted to a raw JSON-schema map via a
// marshal/unmarshal round trip, since the two schema types share the same
// JSON shape (OpenAPI-style) but are different Go types.
func toOpenAITools(cfg *genai.GenerateContentConfig) ([]openai.ChatCompletionToolUnionParam, error) {
	if cfg == nil {
		return nil, nil
	}
	var out []openai.ChatCompletionToolUnionParam
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		for _, decl := range t.FunctionDeclarations {
			if decl == nil {
				continue
			}
			params, err := schemaToParameters(decl.Parameters)
			if err != nil {
				return nil, fmt.Errorf("tool %q: convert parameters: %w", decl.Name, err)
			}
			out = append(out, openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
				Name:        decl.Name,
				Description: openai.String(decl.Description),
				Parameters:  params,
			}))
		}
	}
	return out, nil
}

func schemaToParameters(schema *genai.Schema) (openai.FunctionParameters, error) {
	if schema == nil {
		return nil, nil
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	var params openai.FunctionParameters
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	return params, nil
}

// toOpenAIMessages translates a genai-shaped request (system instruction +
// conversation contents, including any prior function calls/responses)
// into OpenAI chat messages.
func toOpenAIMessages(req *model.LLMRequest) ([]openai.ChatCompletionMessageParamUnion, error) {
	var messages []openai.ChatCompletionMessageParamUnion

	if req.Config != nil && req.Config.SystemInstruction != nil {
		if text := partsText(req.Config.SystemInstruction.Parts); text != "" {
			messages = append(messages, openai.SystemMessage(text))
		}
	}

	for _, content := range req.Contents {
		if content == nil {
			continue
		}
		msgs, err := contentToMessages(content)
		if err != nil {
			return nil, err
		}
		messages = append(messages, msgs...)
	}

	if len(messages) == 0 {
		return nil, fmt.Errorf("no content to send")
	}
	return messages, nil
}

// contentToMessages converts one genai.Content into zero or more OpenAI
// messages. Most contents produce exactly one message, but a content
// carrying function responses produces one "tool" message per response,
// since OpenAI identifies those by tool_call_id rather than by
// conversational role.
func contentToMessages(content *genai.Content) ([]openai.ChatCompletionMessageParamUnion, error) {
	var funcResponses []*genai.FunctionResponse
	var funcCalls []*genai.FunctionCall
	var text strings.Builder

	for _, p := range content.Parts {
		if p == nil {
			continue
		}
		switch {
		case p.FunctionResponse != nil:
			funcResponses = append(funcResponses, p.FunctionResponse)
		case p.FunctionCall != nil:
			funcCalls = append(funcCalls, p.FunctionCall)
		case p.Text != "":
			text.WriteString(p.Text)
		}
	}

	if len(funcResponses) > 0 {
		msgs := make([]openai.ChatCompletionMessageParamUnion, 0, len(funcResponses))
		for _, fr := range funcResponses {
			responseJSON, err := json.Marshal(fr.Response)
			if err != nil {
				return nil, fmt.Errorf("marshal function response %q: %w", fr.Name, err)
			}
			msgs = append(msgs, openai.ToolMessage(string(responseJSON), fr.ID))
		}
		return msgs, nil
	}

	if len(funcCalls) > 0 {
		toolCalls := make([]openai.ChatCompletionMessageToolCallUnionParam, len(funcCalls))
		for i, fc := range funcCalls {
			argsJSON, err := json.Marshal(fc.Args)
			if err != nil {
				return nil, fmt.Errorf("marshal function call args %q: %w", fc.Name, err)
			}
			toolCalls[i] = openai.ChatCompletionMessageToolCallUnionParam{
				OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
					ID: fc.ID,
					Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
						Name:      fc.Name,
						Arguments: string(argsJSON),
					},
				},
			}
		}
		assistantMsg := &openai.ChatCompletionAssistantMessageParam{ToolCalls: toolCalls}
		if text.Len() > 0 {
			assistantMsg.Content = openai.ChatCompletionAssistantMessageParamContentUnion{
				OfString: openai.String(text.String()),
			}
		}
		return []openai.ChatCompletionMessageParamUnion{{OfAssistant: assistantMsg}}, nil
	}

	if text.Len() == 0 {
		return nil, nil
	}
	if content.Role == genai.RoleModel {
		return []openai.ChatCompletionMessageParamUnion{openai.AssistantMessage(text.String())}, nil
	}
	return []openai.ChatCompletionMessageParamUnion{openai.UserMessage(text.String())}, nil
}

func partsText(parts []*genai.Part) string {
	var b strings.Builder
	for _, p := range parts {
		if p != nil && p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// toGenaiContent builds the response Content from an OpenAI message,
// representing any tool calls the model made as FunctionCall parts
// alongside whatever text (if any) accompanied them.
func toGenaiContent(msg openai.ChatCompletionMessage) (*genai.Content, error) {
	var parts []*genai.Part
	if msg.Content != "" {
		parts = append(parts, genai.NewPartFromText(msg.Content))
	}
	for _, tc := range msg.ToolCalls {
		var args map[string]any
		if tc.Function.Arguments != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				return nil, fmt.Errorf("parse tool call %q arguments: %w", tc.Function.Name, err)
			}
		}
		parts = append(parts, &genai.Part{
			FunctionCall: &genai.FunctionCall{
				ID:   tc.ID,
				Name: tc.Function.Name,
				Args: args,
			},
		})
	}
	return &genai.Content{Role: genai.RoleModel, Parts: parts}, nil
}

func toGenaiFinishReason(reason string) genai.FinishReason {
	switch reason {
	case "stop":
		return genai.FinishReasonStop
	case "length":
		return genai.FinishReasonMaxTokens
	case "content_filter":
		return genai.FinishReasonSafety
	case "tool_calls":
		return genai.FinishReasonStop
	default:
		return genai.FinishReasonOther
	}
}
