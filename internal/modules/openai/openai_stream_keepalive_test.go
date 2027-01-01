package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gemini-web-to-api/internal/commons/configs"
	"gemini-web-to-api/internal/modules/providers"
	"gemini-web-to-api/internal/server"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func newKeepAliveTestController(t *testing.T, interval time.Duration, gen func(ctx context.Context, prompt string, options ...providers.GenerateOption) (*providers.Response, error)) *OpenAIController {
	t.Helper()
	client := providers.NewVideoTestClient([]providers.ModelInfo{{ID: "gemini-auto"}}, nil)
	t.Cleanup(func() { _ = client.Close() })
	svc := NewOpenAIService(client, zap.NewNop())
	svc.generate = gen
	ctrl := NewOpenAIController(svc, zap.NewNop())
	ctrl.SetSSEKeepAliveInterval(interval)
	return ctrl
}

func collectSSEText(body string) string {
	var b strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := strings.TrimPrefix(line, "data: ")
		if raw == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(raw), &chunk); err == nil && len(chunk.Choices) > 0 {
			b.WriteString(chunk.Choices[0].Delta.Content)
		}
	}
	return b.String()
}

func newStreamTestReq(t *testing.T) *http.Request {
	t.Helper()
	body := `{"model":"gemini-auto","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestStreamFastErrorReturnsRealHTTPStatus(t *testing.T) {
	ctrl := newKeepAliveTestController(t, 200*time.Millisecond, func(ctx context.Context, prompt string, options ...providers.GenerateOption) (*providers.Response, error) {
		return nil, ErrInvalidToolCall
	})
	app := fiber.New()
	ctrl.Register(app.Group("/openai/v1"))

	resp, err := app.Test(newStreamTestReq(t))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 502 (body=%s)", resp.StatusCode, string(body))
	}
}

func TestStreamFastSuccessSkipsKeepAlive(t *testing.T) {
	ctrl := newKeepAliveTestController(t, 300*time.Millisecond, func(ctx context.Context, prompt string, options ...providers.GenerateOption) (*providers.Response, error) {
		return &providers.Response{Text: "fast reply", Model: "gemini-auto"}, nil
	})
	app := fiber.New()
	ctrl.Register(app.Group("/openai/v1"))

	resp, err := app.Test(newStreamTestReq(t))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if strings.Contains(body, ": keep-alive") {
		t.Fatalf("fast response should not emit keep-alive comment, got: %s", body)
	}
	if collectSSEText(body) != "fast reply" || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("missing expected SSE payload or [DONE], got: %s", body)
	}
}

func TestStreamSlowSuccessEmitsKeepAliveThenChunks(t *testing.T) {
	ctrl := newKeepAliveTestController(t, 40*time.Millisecond, func(ctx context.Context, prompt string, options ...providers.GenerateOption) (*providers.Response, error) {
		select {
		case <-time.After(180 * time.Millisecond):
			return &providers.Response{Text: "slow reply", Model: "gemini-auto"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	app := fiber.New()
	ctrl.Register(app.Group("/openai/v1"))

	resp, err := app.Test(newStreamTestReq(t))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	keepAliveCount := strings.Count(body, ": keep-alive\n\n")
	if keepAliveCount < 2 {
		t.Fatalf("keep-alive count = %d, want >= 2 (body=%q)", keepAliveCount, body)
	}
	if collectSSEText(body) != "slow reply" || !strings.Contains(body, "data: [DONE]\n\n") {
		t.Fatalf("missing expected SSE payload or [DONE], got: %q", body)
	}
}

func TestStreamSlowErrorEmitsStructuredSSEErrorWithoutDone(t *testing.T) {
	ctrl := newKeepAliveTestController(t, 30*time.Millisecond, func(ctx context.Context, prompt string, options ...providers.GenerateOption) (*providers.Response, error) {
		select {
		case <-time.After(120 * time.Millisecond):
			return nil, errors.New("generate failed with status: 429")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	app := fiber.New()
	ctrl.Register(app.Group("/openai/v1"))

	resp, err := app.Test(newStreamTestReq(t))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers already flushed after grace period)", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if !strings.Contains(body, ": keep-alive\n\n") {
		t.Fatalf("expected keep-alive before late error, got: %q", body)
	}
	if strings.Contains(body, "[ERROR]") || strings.Contains(body, `"finish_reason":"stop"`) || strings.Contains(body, "data: [DONE]") {
		t.Fatalf("late error must not disguise as normal completion or emit [DONE], got: %q", body)
	}

	var foundErr bool
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var payload struct {
			Error *struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err == nil && payload.Error != nil {
			foundErr = true
			if payload.Error.Type != "rate_limit_error" || payload.Error.Code != "rate_limit_exceeded" {
				t.Fatalf("unexpected error mapping: %+v", payload.Error)
			}
		}
	}
	if !foundErr {
		t.Fatalf("expected structured SSE error frame, got: %q", body)
	}
}

func TestStreamClientDisconnectCancelsUpstreamAndReleasesSlot(t *testing.T) {
	var callNum atomic.Int32
	canceled := make(chan struct{}, 1)

	ctrl := newKeepAliveTestController(t, 40*time.Millisecond, func(ctx context.Context, prompt string, options ...providers.GenerateOption) (*providers.Response, error) {
		n := callNum.Add(1)
		if n == 1 {
			<-ctx.Done()
			canceled <- struct{}{}
			return nil, ctx.Err()
		}
		return &providers.Response{Text: "second ok", Model: "gemini-auto"}, nil
	})

	app := fiber.New()
	guard := server.NewInferenceGuard(&configs.Config{
		Gemini: configs.GeminiConfig{
			MaxConcurrent:          1,
			ConcurrencyWaitSeconds: 2,
		},
	}, zap.NewNop())
	ctrl.Register(app.Group("/openai/v1", guard...))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		_ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	defer app.Shutdown()

	url := "http://" + ln.Addr().String() + "/openai/v1/chat/completions"
	req1, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"gemini-auto","stream":true,"messages":[{"role":"user","content":"hang"}]}`))
	req1.Header.Set("Content-Type", "application/json")

	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp1, err := httpClient.Do(req1)
	if err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	// Read until the initial ": keep-alive" arrives, then abruptly close TCP.
	reader := bufio.NewReader(resp1.Body)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading initial keep-alive: %v", err)
	}
	if strings.TrimSpace(line) != ": keep-alive" {
		t.Fatalf("first SSE line = %q, want : keep-alive", line)
	}
	_ = resp1.Body.Close()

	// Next keep-alive tick should detect the closed socket and cancel ctx.
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream context was not canceled after client disconnect")
	}

	// Slot must now be free so request 2 succeeds immediately.
	req2, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"gemini-auto","stream":true,"messages":[{"role":"user","content":"next"}]}`))
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := httpClient.Do(req2)
	if err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("request 2 status = %d, want 200 (body=%s)", resp2.StatusCode, string(body))
	}
	body2, _ := io.ReadAll(resp2.Body)
	if collectSSEText(string(body2)) != "second ok" {
		t.Fatalf("request 2 body = %q, want 'second ok'", string(body2))
	}
}
