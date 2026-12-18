package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/mainvec/mvep/runtime/go/mvep"
	"github.com/mainvec/mvep/runtime/go/mvep/mcp"
	"github.com/mainvec/ugo/cli"
	oenc "github.com/mainvec/ugo/oencoding"
)

// WithMCPServerConfig customizes the MCP ServerConfig used by the
// `<namespace> mcp` subcommand (for example server name, version,
// instructions, or BeforeCall hook).
func WithMCPServerConfig(cfg mcp.ServerConfig) Option {
	return func(a *App) { a.mcpServerCfg = cfg }
}

// WithMCPOptions adds mcp.PackageOption settings applied when `<namespace> mcp`
// projects the package descriptor into MCP tools (for example WithFilter,
// WithExclude, WithToolNamer, or WithToolCustomizer).
func WithMCPOptions(opts ...mcp.PackageOption) Option {
	return func(a *App) { a.mcpPkgOpts = append(a.mcpPkgOpts, opts...) }
}

// registerMCP adds the `mcp` verb to the reserved namespace group:
// `svc mvep mcp [--addr 127.0.0.1:8080] [--path /mcp]`. Without --addr it
// serves MCP over stdio (stdin/stdout); with --addr it serves MCP Streamable
// HTTP on the specified address.
func (a *App) registerMCP(ns *cli.Command) {
	var (
		addr string
		path string
	)
	cmd := &cli.Command{
		Usage: "mcp",
		Short: "serve commands as an MCP tool server (stdio or HTTP)",
		Long: `Starts a Model Context Protocol (MCP) tool server exposing every
non-hidden command in the package and dispatching through the CLI's configured
executor (in-process or remote daemon).

By default, serves newline-delimited JSON-RPC 2.0 over stdio (stdin/stdout).
Pass --addr (e.g. --addr 127.0.0.1:8080) to serve Streamable HTTP instead.`,
		Args: func(c *cli.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("%s takes no positional arguments", c.CommandPath())
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "serve Streamable HTTP on this address instead of stdio (e.g. 127.0.0.1:8080)")
	cmd.Flags().StringVar(&path, "path", "/mcp", "HTTP endpoint path when --addr is set")
	cmd.RunE = func(ctx *cli.Context, args []string) error {
		return a.mcpVerb(ctx, addr, path)
	}
	ns.AddCommand(cmd)
}

func (a *App) mcpVerb(ctx *cli.Context, addr, path string) error {
	srv := mcp.NewServer(a.mcpServerCfg)
	if err := srv.RegisterPackage(a.desc, a.mcpCmdHandler(), a.mcpPkgOpts...); err != nil {
		return err
	}
	if addr != "" {
		return a.serveMCPHTTP(ctx, srv, addr, path)
	}
	// When running on real os.Stdout, redirect os.Stdout -> os.Stderr so
	// accidental fmt.Println calls inside handlers never corrupt JSON-RPC framing.
	out := a.stdout
	if out == os.Stdout {
		realStdout := os.Stdout
		os.Stdout = os.Stderr
		defer func() { os.Stdout = realStdout }()
		out = realStdout
	}
	return srv.ServeStream(ctx, a.stdin, out)
}

func (a *App) serveMCPHTTP(ctx context.Context, srv *mcp.Server, addr, path string) error {
	if path == "" {
		path = "/mcp"
	}
	if path[0] != '/' {
		path = "/" + path
	}
	mux := http.NewServeMux()
	mux.Handle(path, srv.HTTPHandler())

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("mcp http listen %s: %w", addr, err)
	}
	fmt.Fprintf(a.stderr, "MCP Streamable HTTP server listening on http://%s%s\n", ln.Addr().String(), path)

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

// mcpCmdHandler adapts the CLI's decode + runCore execution pipeline to
// mvep.CmdHandler so local executors, remote daemon executors, and pre/post
// hooks work identically over MCP. Writes from hooks/executors through the
// *cli.Context are routed to stderr so stdout remains clean JSON-RPC framing.
func (a *App) mcpCmdHandler() mvep.CmdHandler {
	return func(reqCtx context.Context, req *mvep.CmdReq) (resp *mvep.CmdResp) {
		defer func() {
			if r := recover(); r != nil {
				resp = mvep.NewCmdRespError("internal_error", "internal server error")
			}
		}()

		cmdDesc, ok := a.commands[req.Cmd]
		if !ok {
			return mvep.NewCmdRespError("unknown_command", fmt.Sprintf("unknown command %s", req.Cmd))
		}

		enc, ok := oenc.LookupEncoding("application/json")
		if !ok {
			return mvep.NewCmdRespError("unsupported_media_type", "no application/json encoder registered")
		}

		cmd := cmdDesc.New()
		if len(req.Payload) > 0 {
			if err := enc.Decode(req.Payload, cmd); err != nil {
				return mvep.NewCmdRespError("decode_error", fmt.Sprintf("failed to decode command data: %v", err))
			}
		}

		base := mvep.ContextWithCmdReq(reqCtx, req)
		base = mvep.ContextWithCmdResp(base, mvep.NewCmdResp(nil))
		// Route *cli.Context writes to stderr because stdout is owned by MCP stdio framing.
		ioctx := cli.ContextWithIO(base, a.stdin, a.stderr, a.stderr)

		result, err := a.runCore(ioctx, cmdDesc, cmd)
		if err != nil {
			var ec *ErrorCode
			if errors.As(err, &ec) {
				return mvep.NewCmdRespError(ec.Code, ec.Message)
			}
			return mvep.NewCmdRespError("command_error", err.Error())
		}

		payload, err := encodeResult(result)
		if err != nil {
			return mvep.NewCmdRespError("encode_error", err.Error())
		}

		out := mvep.NewCmdResp(payload)
		if cr := mvep.CmdRespFromContext(base); cr != nil {
			out.Headers = cr.Headers
		}
		return out
	}
}
