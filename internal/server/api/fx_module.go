package api

import (
	"context"

	"go.uber.org/fx"
)

var Module = fx.Module("api",
	fx.Provide(NewOpenAIHandlers),
	fx.Provide(NewAnthropicHandlers),
	fx.Provide(NewGeminiHandlers),
	fx.Provide(NewAiSDKHandlers),
	fx.Provide(NewPlaygroundHandlers),
	fx.Provide(NewSystemHandlers),
	fx.Provide(NewAuthHandlers),
	fx.Provide(NewAPIKeyHandlers),
	fx.Provide(NewJinaHandlers),
	fx.Provide(NewTypeSafeHandlers),
	fx.Provide(NewDoubaoHandlers),
	fx.Provide(NewCodexHandlers),
	fx.Provide(NewClaudeCodeHandlers),
	fx.Provide(NewAntigravityHandlers),
	fx.Provide(NewCopilotHandlers),
	fx.Provide(NewRequestContentHandlers),
	fx.Provide(NewRequestPreviewHandlers),
	fx.Provide(NewQoderGatewayHandlers),
	fx.Invoke(initLogger),
	// The Qoder gateway buffers usage writes on a bounded queue; drain it on a
	// graceful stop so billing rows are not lost.
	fx.Invoke(func(lc fx.Lifecycle, h *QoderGatewayHandlers) {
		lc.Append(fx.Hook{
			OnStop: func(ctx context.Context) error {
				h.Close(ctx)

				return nil
			},
		})
	}),
)
