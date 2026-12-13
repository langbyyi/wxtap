// Request-interception IPC surface. The service (internal/api/ipc/intercept.go)
// owns the state machine; these handlers are thin adapters so the GUI and MCP
// tools share one implementation.
package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/langbyyi/wxtap/desktop/internal/api/ipc"
)

// interceptCore adapts the lazily-created engine client to the service.
type interceptCore struct{ app *App }

func (c interceptCore) Evaluate(ctx context.Context, expression string, timeoutMs int) (any, error) {
	client, err := c.app.currentEngine()
	if err != nil {
		return nil, err
	}
	return client.Evaluate(ctx, expression, timeoutMs)
}

func (a *App) registerInterceptHandlers(r *ipc.Router) {
	r.Register("wxapi.interceptStart", func(_ context.Context, params json.RawMessage) (any, error) {
		if a.intercept == nil {
			return nil, fmt.Errorf("拦截服务不可用")
		}
		var args ipc.InterceptStartParams
		if len(params) > 0 {
			if err := json.Unmarshal(params, &args); err != nil {
				return nil, err
			}
		}
		return a.intercept.Start(args)
	})
	r.Register("wxapi.interceptStop", func(context.Context, json.RawMessage) (any, error) {
		if a.intercept == nil {
			return nil, fmt.Errorf("拦截服务不可用")
		}
		return a.intercept.Stop(), nil
	})
	r.Register("wxapi.interceptState", func(context.Context, json.RawMessage) (any, error) {
		if a.intercept == nil {
			return nil, fmt.Errorf("拦截服务不可用")
		}
		return a.intercept.State(), nil
	})
	r.Register("wxapi.interceptResolve", func(_ context.Context, params json.RawMessage) (any, error) {
		if a.intercept == nil {
			return nil, fmt.Errorf("拦截服务不可用")
		}
		var args ipc.InterceptResolveParams
		if err := json.Unmarshal(params, &args); err != nil {
			return nil, err
		}
		return a.intercept.Resolve(args)
	})
}
