package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gemini-web-to-api/internal/commons/configs"
	"gemini-web-to-api/internal/commons/utils"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

// New creates a new Fiber app instance
func NewGeminiWebToAPI(log *zap.Logger, cfg *configs.Config) *fiber.App {
	app := fiber.New(fiber.Config{
		AppName: "Gemini Web To API",
	})

	app.Use(cors.New(cors.Config{
		AllowOrigins:     []string{"*"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization", "X-Requested-With", "x-api-key", "anthropic-version"},
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"},
		AllowCredentials: false,
	}))

	app.Use(recover.New())

	if cfg.RateLimit.Enabled {
		cookieAPIKey := strings.TrimSpace(cfg.Gemini.CookieAPIKey)
		app.Use(limiter.New(limiter.Config{
			Max:        cfg.RateLimit.MaxRequests,
			Expiration: time.Duration(cfg.RateLimit.WindowMs) * time.Millisecond,
			// Only authenticated status reads are exempt, so guessing the key
			// stays rate limited.
			Next: func(c fiber.Ctx) bool {
				return c.Method() == fiber.MethodGet && c.Path() == "/admin/cookies" &&
					utils.BearerTokenMatches(c.Get("Authorization"), cookieAPIKey)
			},
		}))
	}

	app.Get("/docs", ScalarUI)
	app.Get("/openapi.json", OpenAPISpec)

	app.Get("/health", HealthCheck)

	return app
}

func HealthCheck(c fiber.Ctx) error {
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"status":  "ok",
		"service": "gemini-web-to-api",
	})
}

// Guard is the middleware chain that guards the inference endpoints. It is
// created once and shared by all protocol groups, so the cap and the pacing
// apply across the whole server and not per route group.
type Guard []any

// NewInferenceGuard builds the middleware chain that guards the inference
// endpoints: a cap on the requests in flight and the pacing that spaces the
// upstream calls out. The concurrency limit runs before the pacer. Both apply
// only to inference requests (see isInferenceRequest); the other routes of a
// group pass straight through.
func NewInferenceGuard(cfg *configs.Config, log *zap.Logger) Guard {
	var handlers Guard
	if cfg.Gemini.MaxConcurrent > 0 {
		handlers = append(handlers, inferenceOnly(concurrencyLimit(
			cfg.Gemini.MaxConcurrent,
			time.Duration(cfg.Gemini.ConcurrencyWaitSeconds)*time.Second,
			log,
		)))
	}
	if cfg.Gemini.MaxGapMs > 0 {
		pacer := newRequestPacer(
			time.Duration(cfg.Gemini.MinGapMs)*time.Millisecond,
			time.Duration(cfg.Gemini.MaxGapMs)*time.Millisecond,
		)
		handlers = append(handlers, inferenceOnly(pacer.pacingDelay))
	}
	return handlers
}

// Register404Handler registers the 404 handler for unmatched routes
// This must be called AFTER all other routes are registered
func Register404Handler(app *fiber.App) {
	app.All("*", func(c fiber.Ctx) error {
		method := c.Method()
		path := c.Path()
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"status":  fiber.StatusNotFound,
			"error":   "Not Found",
			"message": fmt.Sprintf("Cannot %s %s", method, path),
		})
	})
}

// RegisterFiberLifecycle registers the Fiber app lifecycle hooks
func RegisterFiberLifecycle(lc fx.Lifecycle, app *fiber.App, cfg *configs.Config, log *zap.Logger) {
	port := cfg.Server.Port
	address := fmt.Sprintf(":%s", port)

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			Register404Handler(app)
			log.Info("Starting server", zap.String("address", address))
			// Start server in a goroutine to not block
			go func() {
				if err := app.Listen(address); err != nil {
					log.Error("Server error", zap.Error(err))
				}
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			log.Info("Shutting down server")
			return app.ShutdownWithContext(ctx)
		},
	})
}
