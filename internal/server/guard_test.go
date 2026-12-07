package server

import (
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gemini-web-to-api/internal/commons/configs"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func TestInferenceGuardCapsConcurrency(t *testing.T) {
	cfg := &configs.Config{}
	cfg.Gemini.MaxConcurrent = 1
	cfg.Gemini.ConcurrencyWaitSeconds = 5
	cfg.Gemini.MinGapMs = 0
	cfg.Gemini.MaxGapMs = 0

	app := fiber.New()
	var inFlight, peak int32
	guard := NewInferenceGuard(cfg, zap.NewNop())
	app.Post("/v1/test", guard[0], append(guard[1:], func(c fiber.Ctx) error {
		cur := atomic.AddInt32(&inFlight, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if cur <= old || atomic.CompareAndSwapInt32(&peak, old, cur) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		return c.SendString("ok")
	})...)

	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			if _, err := app.Test(httptest.NewRequest("POST", "/v1/test", nil)); err != nil {
				t.Errorf("request failed: %v", err)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		<-done
	}

	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("peak in-flight was %d, want 1", got)
	}
}

func TestInferenceGuardPacesRequests(t *testing.T) {
	cfg := &configs.Config{}
	cfg.Gemini.MaxConcurrent = 0
	cfg.Gemini.ConcurrencyWaitSeconds = 0
	cfg.Gemini.MinGapMs = 150
	cfg.Gemini.MaxGapMs = 150

	app := fiber.New()
	guard := NewInferenceGuard(cfg, zap.NewNop())
	app.Post("/v1/test", guard[0], append(guard[1:], func(c fiber.Ctx) error {
		return c.SendString("ok")
	})...)

	if _, err := app.Test(httptest.NewRequest("POST", "/v1/test", nil)); err != nil {
		t.Fatalf("request failed: %v", err)
	}

	start := time.Now()
	if _, err := app.Test(httptest.NewRequest("POST", "/v1/test", nil)); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("second request returned after %v, want at least 150ms", elapsed)
	}
}

// The guard is shared by all protocol groups, so the cap applies across the
// whole server rather than per group.
func TestInferenceGuardIsSharedAcrossGroups(t *testing.T) {
	cfg := &configs.Config{}
	cfg.Gemini.MaxConcurrent = 1
	cfg.Gemini.ConcurrencyWaitSeconds = 5
	cfg.Gemini.MinGapMs = 0
	cfg.Gemini.MaxGapMs = 0

	app := fiber.New()
	var inFlight, peak int32
	guard := NewInferenceGuard(cfg, zap.NewNop())

	handler := func(c fiber.Ctx) error {
		cur := atomic.AddInt32(&inFlight, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if cur <= old || atomic.CompareAndSwapInt32(&peak, old, cur) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		return c.SendString("ok")
	}

	openai := app.Group("/openai")
	openai.Post("/v1/test", guard[0], append(guard[1:], handler)...)
	claude := app.Group("/claude")
	claude.Post("/v1/test", guard[0], append(guard[1:], handler)...)

	done := make(chan struct{})
	for _, path := range []string{"/openai/v1/test", "/claude/v1/test"} {
		go func(p string) {
			defer func() { done <- struct{}{} }()
			if _, err := app.Test(httptest.NewRequest("POST", p, nil)); err != nil {
				t.Errorf("request failed: %v", err)
			}
		}(path)
	}
	for i := 0; i < 2; i++ {
		<-done
	}

	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("peak in-flight across groups was %d, want 1", got)
	}
}
