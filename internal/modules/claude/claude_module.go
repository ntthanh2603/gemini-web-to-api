package claude

import (
	"gemini-web-to-api/internal/server"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/fx"
)

var Module = fx.Options(
	fx.Provide(NewClaudeService),
	fx.Provide(NewClaudeController),
	fx.Invoke(RegisterRoutes),
)

func RegisterRoutes(app *fiber.App, c *ClaudeController, guard server.Guard) {
	// Claude routes (prefixed with /claude)
	claudeGroup := app.Group("/claude")
	claudeV1 := claudeGroup.Group("/v1", guard...)
	c.Register(claudeV1)
}
