package openai

import (
	"time"

	"gemini-web-to-api/internal/commons/configs"
	"gemini-web-to-api/internal/server"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/fx"
)

var Module = fx.Options(
	fx.Provide(NewOpenAIService),
	fx.Provide(NewOpenAIController),
	fx.Invoke(RegisterRoutes),
)

func RegisterRoutes(app *fiber.App, c *OpenAIController, cfg *configs.Config, guard server.Guard) {
	if cfg != nil {
		c.SetSSEKeepAliveInterval(time.Duration(cfg.Gemini.SSEKeepAliveSeconds) * time.Second)
	}
	// OpenAI routes (prefixed with /openai)
	openaiGroup := app.Group("/openai")
	openaiV1 := openaiGroup.Group("/v1", guard...)
	c.Register(openaiV1)
}
