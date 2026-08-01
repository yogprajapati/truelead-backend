// Package llm adapts external LLM providers to ADK-Go 2.0's model.LLM
// interface.
package llm

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math/rand"
	"time"

	"golang.org/x/time/rate"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/genai"

	"github.com/yogprajapati/truelead-backend/config"
)

// GeminiModel wraps ADK-Go's built-in Gemini model.LLM implementation
// (google.golang.org/adk/v2/model/gemini) with a proactive per-minute rate
// limiter and retry-with-backoff on 429/5xx responses. The Gemini API free
// tier enforces a strict requests-per-minute cap per model, and this
// system's agent graph fires multiple LLM calls per lead without one — an
// uncapped burst pushes agents into repeated 429s under normal batch load.
type GeminiModel struct {
	inner          model.LLM
	limiter        *rate.Limiter
	requestTimeout time.Duration
}

// NewGeminiModel builds a GeminiModel for a specific Gemini model (e.g.
// "gemini-2.5-flash-lite"). rpm is the free tier's requests-per-minute cap
// for that model — check https://aistudio.google.com/rate-limit for the
// current value, since Google adjusts these without notice.
func NewGeminiModel(ctx context.Context, cfg config.Gemini, modelName string, rpm int) (*GeminiModel, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("gemini model %q: API key is required", modelName)
	}
	if modelName == "" {
		return nil, fmt.Errorf("gemini model: model name is required")
	}

	inner, err := gemini.NewModel(ctx, modelName, &genai.ClientConfig{APIKey: cfg.APIKey})
	if err != nil {
		return nil, fmt.Errorf("gemini model %q: %w", modelName, err)
	}

	return &GeminiModel{
		inner:          inner,
		limiter:        rate.NewLimiter(rate.Limit(float64(rpm)/60), 1),
		requestTimeout: cfg.RequestTimeout,
	}, nil
}

// Name implements model.LLM.
func (m *GeminiModel) Name() string {
	return m.inner.Name()
}

// GenerateContent implements model.LLM. Streaming calls are passed straight
// through to the underlying Gemini model with no retry, since a partially
// emitted stream can't be safely replayed; retries only apply to
// single-shot calls, which is the only mode this system actually uses (see
// llmagent.ModeSingleTurn in workflow/agents.go).
func (m *GeminiModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		callCtx := ctx
		if m.requestTimeout > 0 {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, m.requestTimeout)
			defer cancel()
		}

		if err := m.limiter.Wait(callCtx); err != nil {
			yield(nil, fmt.Errorf("gemini model %q: rate limiter: %w", m.inner.Name(), err))
			return
		}

		if stream {
			for resp, err := range m.inner.GenerateContent(callCtx, req, stream) {
				if !yield(resp, err) {
					return
				}
			}
			return
		}

		resp, err := m.generateWithRetry(callCtx, req)
		yield(resp, err)
	}
}

// generateWithRetry makes a single-shot GenerateContent call, retrying
// 429 (RESOURCE_EXHAUSTED) and 5xx responses with exponential backoff and
// jitter. Any other error (bad request, auth failure) is returned
// immediately.
func (m *GeminiModel) generateWithRetry(ctx context.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	const maxAttempts = 5

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepBackoff(ctx, attempt); err != nil {
				return nil, fmt.Errorf("gemini model %q: %w", m.inner.Name(), err)
			}
		}

		var resp *model.LLMResponse
		var err error
		for r, e := range m.inner.GenerateContent(ctx, req, false) {
			resp, err = r, e
			break
		}

		if err == nil {
			return resp, nil
		}
		if !isRetryable(err) {
			return nil, fmt.Errorf("gemini model %q: %w", m.inner.Name(), err)
		}
		lastErr = err
	}
	return nil, fmt.Errorf("gemini model %q: exhausted retries: %w", m.inner.Name(), lastErr)
}

// isRetryable reports whether err is a rate-limit or transient server
// error worth retrying.
func isRetryable(err error) bool {
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code == 429 || apiErr.Code >= 500
	}
	return false
}

// sleepBackoff waits an exponentially increasing, jittered delay before a
// retry attempt (attempt 1 -> ~1-1.5s, 2 -> ~2-3s, 3 -> ~4-6s, 4 -> ~8-12s).
func sleepBackoff(ctx context.Context, attempt int) error {
	base := time.Duration(1<<uint(attempt-1)) * time.Second
	jitter := time.Duration(rand.Int63n(int64(base)/2 + 1))
	select {
	case <-time.After(base + jitter):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
