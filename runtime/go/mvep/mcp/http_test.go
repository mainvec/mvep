package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mainvec/mvep/runtime/go/mvep"
	"github.com/mainvec/mvep/runtime/go/mvep/client"
	"github.com/mainvec/mvep/runtime/go/mvep/mcp"
	"github.com/mainvec/mvep/runtime/go/mvep/server"
)

type echoCmd struct {
	Msg string `json:"msg,omitempty"`
}

type echoCmdResult struct {
	Reply string `json:"reply,omitempty"`
}

type echoRunner struct{}

func (echoRunner) RunCmd(ctx context.Context, cmd any) (any, error) {
	switch c := cmd.(type) {
	case *echoCmd:
		user, _ := mvep.UserFromContext(ctx).(string)
		prefix := ""
		if user != "" {
			prefix = user + ":"
		}
		return &echoCmdResult{Reply: prefix + c.Msg}, nil
	default:
		return nil, errors.New("unknown cmd")
	}
}

func echoDesc() *mvep.PackageDesc {
	return &mvep.PackageDesc{
		Name:        "echo",
		SpecVersion: "v1.0.0",
		Commands: []mvep.CommandDesc{
			{
				Name:  "EchoCmd",
				Alias: "echo",
				Desc:  "Echo a message",
				New:   func() any { return &echoCmd{} },
				Fields: []mvep.FieldDesc{
					{Name: "msg", Type: mvep.FieldString, Required: true},
				},
				Result: &mvep.ResultDesc{
					Name: "EchoCmdResult",
					New:  func() any { return &echoCmdResult{} },
					Fields: []mvep.FieldDesc{
						{Name: "reply", Type: mvep.FieldString},
					},
				},
			},
		},
	}
}

type bearerValidator struct{ want string }

func (v bearerValidator) Validate(_ context.Context, token string) (any, error) {
	if token != v.want {
		return nil, errors.New("bad token")
	}
	return "authed-user", nil
}

func TestHTTPHandler_StreamableHTTPAndAuth(t *testing.T) {
	desc := echoDesc()
	pkgHandler := &mvep.PackageHandler{
		Package:       mvep.NewPackageFromDesc(desc),
		CommandRunner: echoRunner{},
		Interceptor: mvep.Chain(
			mvep.RecoveryInterceptor(),
			mvep.AuthInterceptor(bearerValidator{want: "tok-xyz"}),
		),
	}

	srv := mcp.NewServer(mcp.ServerConfig{})
	if err := srv.RegisterPackageHandler(nil, pkgHandler); err != nil {
		t.Fatal(err)
	}

	h := srv.HTTPHandler(mcp.HTTPConfig{MaxBodyBytes: 1024})

	// 1. POST initialize with no Origin -> 200 OK.
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"2025-06-18"`) {
		t.Errorf("initialize body = %s", rec.Body.String())
	}

	// 2. POST notification -> 202 Accepted with empty body.
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Errorf("notification status = %d, want 202", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("notification body should be empty, got %q", rec.Body.String())
	}

	// 3. POST tools/call with Authorization: Bearer token bridges to AuthInterceptor.
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"msg":"hi"}}}`))
	req.Header.Set("Authorization", "Bearer tok-xyz")
	req.Header.Set(mcp.MCPProtocolVersionHeader, "2025-06-18")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var rpcResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil {
		t.Fatal(err)
	}
	res := rpcResp["result"].(map[string]any)
	if res["isError"] == true {
		t.Fatalf("unexpected tool error: %v", res)
	}
	if sc := res["structuredContent"].(map[string]any); sc["reply"] != "authed-user:hi" {
		t.Errorf("structuredContent = %v", sc)
	}

	// 4. Foreign Origin rejected with 403; loopback Origin admitted.
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"ping"}`))
	req.Header.Set("Origin", "https://evil.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("foreign origin status = %d, want 403", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"ping"}`))
	req.Header.Set("Origin", "http://localhost:5173")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("loopback origin status = %d, want 200", rec.Code)
	}

	// 5. Unsupported MCP-Protocol-Version on non-initialize -> 400; on initialize -> negotiates down to LatestProtocolVersion.
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"ping"}`))
	req.Header.Set(mcp.MCPProtocolVersionHeader, "1999-01-01")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad protocol header on ping status = %d, want 400", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"initialize","params":{"protocolVersion":"2099-01-01"}}`))
	req.Header.Set(mcp.MCPProtocolVersionHeader, "2099-01-01")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), mcp.LatestProtocolVersion) {
		t.Errorf("initialize with newer protocol header should negotiate down, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5b. CORS OPTIONS preflight: loopback origin admitted with CORS headers, foreign origin rejected.
	req = httptest.NewRequest(http.MethodOptions, "/mcp", nil)
	req.Header.Set("Origin", "http://localhost:6274")
	req.Header.Set("Access-Control-Request-Headers", "content-type, authorization, x-mvep-tenant")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Errorf("OPTIONS loopback status = %d, want 204", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:6274" {
		t.Errorf("Access-Control-Allow-Origin = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "x-mvep-tenant") {
		t.Errorf("Access-Control-Allow-Headers = %q, want x-mvep-tenant", rec.Header().Get("Access-Control-Allow-Headers"))
	}

	req = httptest.NewRequest(http.MethodOptions, "/mcp", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("OPTIONS foreign origin status = %d, want 403", rec.Code)
	}

	// 6. Oversized body -> 413.
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(bytes.Repeat([]byte("a"), 2048)))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized status = %d, want 413", rec.Code)
	}

	// 7. GET -> 405 Method Not Allowed; DELETE -> 204 No Content.
	req = httptest.NewRequest(http.MethodGet, "/mcp", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", rec.Code)
	}

	req = httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Errorf("DELETE status = %d, want 204", rec.Code)
	}
}

// pipeListener is an in-memory net.Listener backed by net.Pipe, letting full
// HTTP/mvep/server integration tests run without binding OS ports or sockets.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.conns <- c2:
		return c1, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "in-memory-pipe" }

func TestIntegration_MountOnMVEPServerAndRemoteProxy(t *testing.T) {
	desc := echoDesc()
	pkg := mvep.NewPackageFromDesc(desc)

	ln := newPipeListener()
	mvepSrv, err := server.NewServer(&server.ServerConfig{
		Listeners: []server.ListenerConfig{
			{Listener: ln},
		},
		BasePath: "/api",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := mvepSrv.RegisterPackage(pkg, echoRunner{}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}

	inProcMCP := mcp.NewServer(mcp.ServerConfig{Name: "mounted"})
	if err := inProcMCP.RegisterRunner(desc, echoRunner{}, nil); err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	mvepSrv.Handle("/mcp", inProcMCP.HTTPHandler())

	if err := mvepSrv.StartAsync(); err != nil {
		t.Fatalf("StartAsync: %v", err)
	}
	defer func() { _ = mvepSrv.Shutdown() }()

	pipeHTTP := &http.Client{
		Transport: &http.Transport{
			DialContext: ln.DialContext,
		},
	}

	// 1. Call the mounted /mcp Streamable HTTP endpoint directly.
	httpResp, err := pipeHTTP.Post(
		"http://mvep.local/mcp",
		"application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"msg":"direct-http"}}}`),
	)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp status = %d", httpResp.StatusCode)
	}
	var directOut map[string]any
	if err := json.NewDecoder(httpResp.Body).Decode(&directOut); err != nil {
		t.Fatal(err)
	}
	if sc := directOut["result"].(map[string]any)["structuredContent"].(map[string]any); sc["reply"] != "direct-http" {
		t.Errorf("mounted /mcp reply = %v", sc)
	}

	// 2. Build a separate MCP server backed by a real mvep/client.PackageClient
	//    via RegisterRemote (simulating a stdio shim proxying to a daemon).
	mvepClient, err := client.NewClient(client.ClientConfig{
		BaseURL:    "http://mvep.local",
		BasePath:   "/api",
		HTTPClient: pipeHTTP,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer mvepClient.Close()

	pkgClient, err := mvepClient.RegisterPackage(pkg)
	if err != nil {
		t.Fatalf("client RegisterPackage: %v", err)
	}

	remoteMCP := mcp.NewServer(mcp.ServerConfig{Name: "remote-shim"})
	if err := remoteMCP.RegisterRemote(desc, pkgClient); err != nil {
		t.Fatalf("RegisterRemote: %v", err)
	}

	raw, err := remoteMCP.HandleMessage(
		context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"msg":"via-remote-daemon"}}}`),
	)
	if err != nil {
		t.Fatalf("remoteMCP HandleMessage: %v", err)
	}
	if !strings.Contains(string(raw), "via-remote-daemon") {
		t.Errorf("remoteMCP reply = %s", raw)
	}
}
