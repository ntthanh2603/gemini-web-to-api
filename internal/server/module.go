package server

import (
	"go.uber.org/fx"
)

var Module = fx.Options(
	fx.Provide(NewGeminiWebToAPI),
	fx.Provide(NewInferenceGuard),
	fx.Invoke(RegisterFiberLifecycle),
)
