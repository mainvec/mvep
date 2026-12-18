package mcp

import (
	"context"
	"encoding/json"

	"github.com/mainvec/mvep/runtime/go/mvep"
)

// EnvelopeSender sends raw MVEP command envelopes to a remote server.
// *client.PackageClient satisfies this interface directly via SendEnvelope,
// allowing an MCP Server to proxy tool calls to a running MVEP daemon over
// HTTP or Unix socket without importing mvep/client.
type EnvelopeSender interface {
	SendEnvelope(ctx context.Context, req *mvep.CmdReq) (*mvep.CmdResp, error)
}

// ToolHandler handles a custom (non-MVEP) MCP tool registered via
// Server.RegisterTool. Returning a non-nil error surfaces as an MCP tool error
// (isError: true).
type ToolHandler func(ctx context.Context, args json.RawMessage) (*CallToolResult, error)

// PackageHandlerDispatcher adapts an in-process *mvep.PackageHandler to an
// mvep.CmdHandler using JSON encoding. Every tool call flows through
// PackageHandler.ServeCmdReq so the full interceptor chain applies.
func PackageHandlerDispatcher(h *mvep.PackageHandler) mvep.CmdHandler {
	return func(ctx context.Context, req *mvep.CmdReq) *mvep.CmdResp {
		return h.ServeCmdReq(ctx, req, "application/json")
	}
}

// RemoteDispatcher adapts an EnvelopeSender (such as *client.PackageClient) to
// an mvep.CmdHandler. Transport-level errors are wrapped in a CmdResp error
// with code "transport_error".
func RemoteDispatcher(sender EnvelopeSender) mvep.CmdHandler {
	return func(ctx context.Context, req *mvep.CmdReq) *mvep.CmdResp {
		resp, err := sender.SendEnvelope(ctx, req)
		if err != nil {
			return mvep.NewCmdRespError("transport_error", err.Error())
		}
		if resp == nil {
			return mvep.NewCmdRespError("transport_error", "remote sender returned nil response")
		}
		return resp
	}
}

// RunnerDispatcher builds an in-process mvep.CmdHandler from a PackageDesc, a
// CommandRunner, and an optional interceptor chain. If interceptor is nil,
// mvep.RecoveryInterceptor() is installed so a panicking command handler
// returns an MCP tool error instead of terminating the server process.
func RunnerDispatcher(desc *mvep.PackageDesc, runner mvep.CommandRunner, interceptor mvep.CmdInterceptor) mvep.CmdHandler {
	if interceptor == nil {
		interceptor = mvep.RecoveryInterceptor()
	}
	h := &mvep.PackageHandler{
		Package:       mvep.NewPackageFromDesc(desc),
		CommandRunner: runner,
		Interceptor:   interceptor,
	}
	return PackageHandlerDispatcher(h)
}

type requestHeadersContextKey struct{}

// ContextWithHeaders returns a child context carrying MVEP request headers
// (unprefixed keys such as "auth" or "request-id"). When Server executes a
// tools/call with this context, these headers are merged onto CmdReq.Headers
// before ServerConfig.BeforeCall runs.
func ContextWithHeaders(ctx context.Context, headers map[string]string) context.Context {
	if len(headers) == 0 {
		return ctx
	}
	copied := make(map[string]string, len(headers))
	if existing := headersFromContext(ctx); existing != nil {
		for k, v := range existing {
			copied[k] = v
		}
	}
	for k, v := range headers {
		copied[k] = v
	}
	return context.WithValue(ctx, requestHeadersContextKey{}, copied)
}

func headersFromContext(ctx context.Context) map[string]string {
	if m, ok := ctx.Value(requestHeadersContextKey{}).(map[string]string); ok {
		return m
	}
	return nil
}
