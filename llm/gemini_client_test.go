package llm

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// fakeLLM returns a scripted sequence of responses/errors, one per call to
// GenerateContent, and records how many times it was called.
type fakeLLM struct {
	calls   int
	results []struct {
		resp *model.LLMResponse
		err  error
	}
}

func (f *fakeLLM) Name() string { return "fake" }

func (f *fakeLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		i := f.calls
		f.calls++
		if i >= len(f.results) {
			yield(nil, fmt.Errorf("fakeLLM: no scripted result for call %d", i))
			return
		}
		yield(f.results[i].resp, f.results[i].err)
	}
}

func TestIsRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"429 rate limit", genai.APIError{Code: 429, Message: "RESOURCE_EXHAUSTED"}, true},
		{"500 server error", genai.APIError{Code: 500}, true},
		{"503 server error", genai.APIError{Code: 503}, true},
		{"400 bad request", genai.APIError{Code: 400}, false},
		{"401 auth failure", genai.APIError{Code: 401}, false},
		{"wrapped 429", fmt.Errorf("gemini model %q: %w", "x", genai.APIError{Code: 429}), true},
		{"non-API error", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryable(tc.err); got != tc.want {
				t.Errorf("isRetryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestGeminiModel_GenerateWithRetry_SucceedsAfterTransientError(t *testing.T) {
	want := &model.LLMResponse{Content: genai.NewContentFromText("ok", genai.RoleModel)}
	fake := &fakeLLM{results: []struct {
		resp *model.LLMResponse
		err  error
	}{
		{nil, genai.APIError{Code: 429}},
		{nil, genai.APIError{Code: 429}},
		{want, nil},
	}}
	m := &GeminiModel{inner: fake}

	resp, err := m.generateWithRetry(context.Background(), &model.LLMRequest{})
	if err != nil {
		t.Fatalf("generateWithRetry: %v", err)
	}
	if resp != want {
		t.Errorf("resp = %v, want %v", resp, want)
	}
	if fake.calls != 3 {
		t.Errorf("calls = %d, want 3", fake.calls)
	}
}

func TestGeminiModel_GenerateWithRetry_NonRetryableFailsImmediately(t *testing.T) {
	fake := &fakeLLM{results: []struct {
		resp *model.LLMResponse
		err  error
	}{
		{nil, genai.APIError{Code: 400, Message: "bad request"}},
		{&model.LLMResponse{}, nil}, // would succeed if retried — it must not be
	}}
	m := &GeminiModel{inner: fake}

	_, err := m.generateWithRetry(context.Background(), &model.LLMRequest{})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if fake.calls != 1 {
		t.Errorf("calls = %d, want 1 (no retry on non-retryable error)", fake.calls)
	}
}
