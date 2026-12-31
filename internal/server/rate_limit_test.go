package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"gemini-web-to-api/internal/commons/configs"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func TestRateLimitExemptsOnlyAuthenticatedCookieStatus(t *testing.T) {
	cfg := &configs.Config{}
	cfg.Gemini.CookieAPIKey = "key"
	cfg.RateLimit = configs.RateLimitConfig{Enabled: true, MaxRequests: 1, WindowMs: 60000}
	app := NewGeminiWebToAPI(zap.NewNop(), cfg)
	app.Get("/admin/cookies", func(c fiber.Ctx) error { return c.SendStatus(http.StatusOK) })

	get := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/admin/cookies", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	for range 3 {
		if got := get("key"); got != http.StatusOK {
			t.Fatalf("authenticated status = %d, want 200", got)
		}
	}
	get("wrong")
	if got := get("wrong"); got != http.StatusTooManyRequests {
		t.Fatalf("second wrong key = %d, want 429", got)
	}
}
