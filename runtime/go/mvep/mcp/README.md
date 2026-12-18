# mvep/mcp

Serve one or more MVEP packages as a [Model Context Protocol (MCP)](https://modelcontextprotocol.io/)
tool server with zero extra dependencies.

```go
import "github.com/mainvec/mvep/runtime/go/mvep/mcp"
```

Every exposed command in an `*mvep.PackageDesc` becomes an MCP tool returned by
`tools/list` (with both `inputSchema` and `outputSchema`), and every
`tools/call` dispatches through MVEP's `mvep.CmdHandler` envelope pipeline —
whether backed by an in-process `*mvep.PackageHandler`, an `mvep.CommandRunner`,
or a remote MVEP daemon via `*client.PackageClient` (`SendEnvelope`).

## Quick start (stdio)

```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/mainvec/mvep/runtime/go/mvep"
	"github.com/mainvec/mvep/runtime/go/mvep/mcp"
	myservice "github.com/yourorg/yourproject/mvepapi/go"
	"github.com/yourorg/yourproject/mvepapi/go/api"
)

func main() {
	// Stdio transport owns os.Stdout — send all application logs to os.Stderr.
	log.SetOutput(os.Stderr)

	handler := &mvep.PackageHandler{
		Package:       api.NewPackage(),
		CommandRunner: myservice.GetCommandRunner(),
		Interceptor:   mvep.Chain(mvep.RecoveryInterceptor()),
	}

	srv := mcp.NewServer(mcp.ServerConfig{
		Instructions: "Tools for managing myservice.",
	})
	// Passing nil desc auto-discovers it from api.NewPackage() (mvep.PackageDescriber).
	if err := srv.RegisterPackageHandler(nil, handler); err != nil {
		log.Fatal(err)
	}

	if err := srv.ServeStdio(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

## Multi-package & Streamable HTTP (`mvep/server`)

`Server.HTTPHandler()` implements the stateless MCP Streamable HTTP transport
(`POST` -> `200 OK` JSON / `202 Accepted` for notifications, `OPTIONS` -> `204`
CORS preflight, `DELETE` -> `204`, `GET` -> `405`, loopback `Origin` guard by
default, `MCP-Protocol-Version` validation, and `x-mvep-*` /
`Authorization: Bearer` header bridging):

```go
mcpSrv := mcp.NewServer(mcp.ServerConfig{
	Name:    "platform",
	Version: "v1.0.0",
})
_ = mcpSrv.RegisterPackageHandler(nil, authHandler, mcp.WithPrefix("auth"))
_ = mcpSrv.RegisterPackageHandler(nil, billingHandler, mcp.WithPrefix("billing"))

// Mount directly on an existing mvep/server.Server or http.ServeMux.
mvepSrv.Handle("/mcp", mcpSrv.HTTPHandler())
```

## Proxying to a running MVEP daemon (`RegisterRemote`)

`*client.PackageClient` satisfies `mcp.EnvelopeSender` via `SendEnvelope`, so a
stdio MCP shim can forward tool calls to an existing MVEP daemon over a Unix
socket or HTTP without duplicating handlers:

```go
pkgClient, _ := mvepClient.RegisterPackage(api.NewPackage())

srv := mcp.NewServer(mcp.ServerConfig{})
_ = srv.RegisterRemote(api.Describe(), pkgClient)
_ = srv.ServeStdio(context.Background())
```

## CLI integration (`mvep/cli`)

Every descriptor-driven CLI built with `mvep/cli` automatically exposes a stdio
MCP server under the reserved namespace:

```sh
mycli mvep mcp                          # stdio (for Claude Code, Cursor, etc.)
mycli mvep mcp --addr 127.0.0.1:8080    # Streamable HTTP at http://127.0.0.1:8080/mcp
```

It dispatches through the CLI's configured `Executor` (local or remote daemon)
and hooks. Customize it with `cli.WithMCPServerConfig(...)` and
`cli.WithMCPOptions(...)`.

## Tool naming, filtering, and customization

By default (`mcp.DefaultToolNamer`):

- The leaf name is `CommandDesc.Alias` when set, otherwise acronym-aware
  `snake_case(CommandDesc.Name)` (e.g. `GetHTTPStatus` → `get_http_status`).
- When `CommandDesc.Group` is set, its `/`-separated segments are joined with `_`
  and prefixed: e.g. `Group: "server/tls"`, `Alias: "rotate"` → `server_tls_rotate`.
- Commands in hidden groups (`GroupDesc.Hidden: true`, including nested child
  groups) are excluded by default (`WithIncludeHidden(true)` opts them back in).
- Any invalid tool name or cross-package collision fails registration atomically.

Per-package options (`mcp.PackageOption`):

- `WithPrefix("billing")` — prefix all tools from a package.
- `WithToolNamer(mcp.DescriptorNameToolNamer)` — use canonical `CommandDesc.Name` verbatim or supply a custom namer.
- `WithFilter(fn)`, `WithInclude(names...)`, `WithExclude(names...)` — curate exposed commands.
- `WithIncludeHidden(true)` — expose commands in hidden groups.
- `WithOutputSchema(false)` — disable `outputSchema` emission (enabled by default).
- `WithToolCustomizer(fn)` — attach MCP `Title` and `ToolAnnotations` (`ReadOnlyHint`, `DestructiveHint`, `IdempotentHint`, `OpenWorldHint`).

Custom (non-MVEP) tools can also be registered alongside package tools via
`Server.RegisterTool(tool, handler)`.

## Auth & headers (`BeforeCall`)

- On Streamable HTTP, `DefaultHTTPHeaderMapper` extracts `x-mvep-*` headers and
  maps `Authorization: Bearer <token>` to `"auth"` automatically, so
  `mvep.AuthInterceptor` works end-to-end.
- On stdio (or for custom auth/tenant policies on any transport), set
  `ServerConfig.BeforeCall` to populate `req.Headers`, attach
  `mvep.WithLocalTrust(ctx)`, or reject disallowed calls before dispatch.

## Schema mapping & validation

`SchemasFromPackage` maps all 14 `mvep.FieldType` values onto JSON Schema:

| `mvep.FieldType` | JSON Schema |
| --- | --- |
| `FieldString` | `{"type": "string"}` |
| `FieldBool` | `{"type": "boolean"}` |
| `FieldInt32`, `FieldInt64`, `FieldSint32` | `{"type": "integer"}` |
| `FieldUint32` | `{"type": "integer", "minimum": 0}` |
| `FieldFloat`, `FieldDouble` | `{"type": "number"}` |
| `FieldBytes` | `{"type": "string", "format": "byte", "description": "base64-encoded bytes"}` |
| `FieldTimestamp` | `{"type": "string", "format": "date-time"}` |
| `FieldDuration` | Input: `{"type": "string", "description": "duration string (e.g. '5s', '500ms', '1m30s')"}` (normalized to int64 ns; integer ns also accepted); Output: `{"type": "integer", "description": "duration in nanoseconds"}` |
| `FieldUUID` | `{"type": "string", "format": "uuid"}` |
| `FieldMap` | `{"type": "object"}` (permissive — descriptor carries no value type) |
| `FieldRecord` | Nested object resolved via `PackageDesc.Record`, with cycle guard |
| `Repeated: true` | `{"type": "array", "items": ...}` |

- Unknown arguments (including casing/underscore mismatches like `userName` for
  `user_name`, which report a suggestion instead of being silently dropped by
  `encoding/json`) and missing required arguments are rejected before dispatch
  and returned as MCP tool errors (`isError: true`).
- Successful `tools/call` responses include both `content` (text JSON fallback)
  and `structuredContent` (parsed JSON object for MCP `2025-06-18`+ clients).
- Protocol versions `2025-11-25`, `2025-06-18`, `2025-03-26`, and `2024-11-05`
  are negotiated in `initialize`, with `notifications/cancelled` wired to
  per-request context cancellation on stream transports.
- Tool names are validated against `^[a-zA-Z0-9_-]{1,64}$` for compatibility
  with OpenAI/ChatGPT, Anthropic/Claude, and Gemini.

## Constraints

- **Plain format only.** `tools/call` decodes JSON arguments via
  `application/json` (stdlib JSON), matching `mvep/cli`.
- **No async jobs over MCP yet.** `SubmitJob` / `GetJobStatus` rely on MVEP
  request/response headers.
