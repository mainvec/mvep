package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mainvec/mvep/runtime/go/mvep"
)

type testAddress struct {
	City string `json:"city,omitempty"`
}

type greetCmd struct {
	UserName string            `json:"user_name,omitempty"`
	Count    int32             `json:"count,omitempty"`
	Timeout  time.Duration     `json:"timeout,omitempty"`
	Address  *testAddress      `json:"address,omitempty"`
	Meta     map[string]string `json:"meta,omitempty"`
}

type greetCmdResult struct {
	Greeting string        `json:"greeting,omitempty"`
	City     string        `json:"city,omitempty"`
	Timeout  time.Duration `json:"timeout,omitempty"`
}

type voidCmd struct{}
type voidCmdResult struct{}

type failCmd struct{}
type failCmdResult struct{}

type panicCmd struct{}
type panicCmdResult struct{}

type slowCmd struct{}
type slowCmdResult struct {
	Status string `json:"status,omitempty"`
}

type testRunner struct {
	slowStarted  chan struct{}
	slowCanceled atomic.Bool
}

func (r *testRunner) RunCmd(ctx context.Context, cmd any) (any, error) {
	switch c := cmd.(type) {
	case *greetCmd:
		city := ""
		if c.Address != nil {
			city = c.Address.City
		}
		return &greetCmdResult{
			Greeting: "hello " + c.UserName,
			City:     city,
			Timeout:  c.Timeout,
		}, nil
	case *voidCmd:
		return nil, nil
	case *failCmd:
		return nil, errors.New("boom from handler")
	case *panicCmd:
		panic("unexpected handler crash")
	case *slowCmd:
		if r.slowStarted != nil {
			select {
			case <-r.slowStarted:
			default:
				close(r.slowStarted)
			}
		}
		select {
		case <-ctx.Done():
			r.slowCanceled.Store(true)
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return &slowCmdResult{Status: "done"}, nil
		}
	default:
		return nil, errors.New("unknown command")
	}
}

func newTestPackage() (*mvep.PackageDesc, *mvep.PackageHandler, *testRunner) {
	desc := &mvep.PackageDesc{
		Name:        "greeter",
		SpecVersion: "v1.2.3",
		Records: []mvep.RecordDesc{
			{
				Name: "Address",
				Fields: []mvep.FieldDesc{
					{Name: "city", Type: mvep.FieldString, Required: true},
				},
			},
		},
		Commands: []mvep.CommandDesc{
			{
				Name:  "GreetCmd",
				Alias: "greet",
				Group: "social",
				Desc:  "Greet a user",
				New:   func() any { return &greetCmd{} },
				Fields: []mvep.FieldDesc{
					{Name: "user_name", Type: mvep.FieldString, Required: true, Desc: "User name"},
					{Name: "count", Type: mvep.FieldInt32},
					{Name: "timeout", Type: mvep.FieldDuration},
					{Name: "address", Type: mvep.FieldRecord, Ref: &mvep.RecordDesc{Name: "Address"}},
					{Name: "meta", Type: mvep.FieldMap},
				},
				Result: &mvep.ResultDesc{
					Name: "GreetCmdResult",
					New:  func() any { return &greetCmdResult{} },
					Fields: []mvep.FieldDesc{
						{Name: "greeting", Type: mvep.FieldString},
						{Name: "city", Type: mvep.FieldString},
					},
				},
			},
			{
				Name:  "FailCmd",
				Alias: "fail",
				Desc:  "Always returns an error",
				New:   func() any { return &failCmd{} },
				Result: &mvep.ResultDesc{
					Name: "FailCmdResult",
					New:  func() any { return &failCmdResult{} },
				},
			},
			{
				Name:  "PanicCmd",
				Alias: "boom",
				Desc:  "Panics inside handler",
				New:   func() any { return &panicCmd{} },
				Result: &mvep.ResultDesc{
					Name: "PanicCmdResult",
					New:  func() any { return &panicCmdResult{} },
				},
			},
			{
				Name:  "SlowCmd",
				Alias: "slow",
				Desc:  "Waits until canceled",
				New:   func() any { return &slowCmd{} },
				Result: &mvep.ResultDesc{
					Name: "SlowCmdResult",
					New:  func() any { return &slowCmdResult{} },
					Fields: []mvep.FieldDesc{
						{Name: "status", Type: mvep.FieldString},
					},
				},
			},
			{
				Name:  "VoidCmd",
				Alias: "void",
				Desc:  "Returns nil result",
				New:   func() any { return &voidCmd{} },
				Result: &mvep.ResultDesc{
					Name: "VoidCmdResult",
					New:  func() any { return &voidCmdResult{} },
				},
			},
		},
	}

	runner := &testRunner{}
	handler := &mvep.PackageHandler{
		Package:       mvep.NewPackageFromDesc(desc),
		CommandRunner: runner,
		Interceptor:   mvep.Chain(mvep.RecoveryInterceptor()),
	}
	return desc, handler, runner
}

func TestServer_PipeRoundTrip(t *testing.T) {
	_, handler, _ := newTestPackage()
	srv := NewServer(ServerConfig{
		Instructions: "Use social_greet to greet users.",
	})
	// Passing nil desc exercises auto-discovery via mvep.PackageDescriber.
	if err := srv.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatalf("RegisterPackageHandler: %v", err)
	}

	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ServeStream(ctx, clientToSrvR, srvToClientW)
	}()

	reader := bufio.NewReader(srvToClientR)
	send := func(msg string) map[string]any {
		t.Helper()
		if _, err := io.WriteString(clientToSrvW, msg+"\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(line, &out); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		return out
	}

	// 1. initialize negotiates supported version and includes serverInfo + instructions.
	initResp := send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	initRes := initResp["result"].(map[string]any)
	if initRes["protocolVersion"] != "2025-03-26" {
		t.Errorf("protocolVersion = %v, want 2025-03-26", initRes["protocolVersion"])
	}
	if initRes["instructions"] != "Use social_greet to greet users." {
		t.Errorf("instructions = %v", initRes["instructions"])
	}
	info := initRes["serverInfo"].(map[string]any)
	if info["name"] != "greeter" || info["version"] != "v1.2.3" {
		t.Errorf("serverInfo = %v", info)
	}

	// Unsupported protocol version falls back to LatestProtocolVersion.
	initFallback := send(`{"jsonrpc":"2.0","id":"1b","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if got := initFallback["result"].(map[string]any)["protocolVersion"]; got != LatestProtocolVersion {
		t.Errorf("fallback protocolVersion = %v, want %s", got, LatestProtocolVersion)
	}

	// 2. notification must emit no response; verify by immediately sending ping.
	if _, err := io.WriteString(clientToSrvW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"); err != nil {
		t.Fatalf("write notification: %v", err)
	}
	pingResp := send(`{"jsonrpc":"2.0","id":"p1","method":"ping"}`)
	if pingResp["id"] != "p1" {
		t.Errorf("expected ping response id=p1 (notification should produce no reply), got %v", pingResp)
	}

	// 3. tools/list
	listResp := send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(tools))
	}
	firstTool := tools[0].(map[string]any)
	if firstTool["name"] != "social_greet" {
		t.Errorf("first tool = %v, want social_greet", firstTool)
	}
	if firstTool["outputSchema"] == nil {
		t.Errorf("expected outputSchema on social_greet")
	}

	// 4. tools/call happy path with nested record, map, human duration string ("5s"), and structuredContent.
	callResp := send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"social_greet","arguments":{"user_name":"Alice","count":2,"timeout":"5s","address":{"city":"Yerevan"},"meta":{"k":"v"}}}}`)
	callRes := callResp["result"].(map[string]any)
	if callRes["isError"] == true {
		t.Fatalf("unexpected tool error: %v", callRes)
	}
	contentText := callRes["content"].([]any)[0].(map[string]any)["text"].(string)
	var decoded greetCmdResult
	if err := json.Unmarshal([]byte(contentText), &decoded); err != nil {
		t.Fatalf("unmarshal tool content %q: %v", contentText, err)
	}
	if decoded.Greeting != "hello Alice" || decoded.City != "Yerevan" || decoded.Timeout != 5*time.Second {
		t.Errorf("decoded = %+v", decoded)
	}
	structured, ok := callRes["structuredContent"].(map[string]any)
	if !ok || structured["greeting"] != "hello Alice" || structured["city"] != "Yerevan" {
		t.Errorf("structuredContent = %v", callRes["structuredContent"])
	}

	// 4b. integer nanoseconds remain accepted for duration, and void/nil handler normalizes to {} + structuredContent.
	nsResp := send(`{"jsonrpc":"2.0","id":"3b","method":"tools/call","params":{"name":"social_greet","arguments":{"user_name":"Bob","timeout":250000000}}}`)
	nsText := nsResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var nsDecoded greetCmdResult
	if err := json.Unmarshal([]byte(nsText), &nsDecoded); err != nil || nsDecoded.Timeout != 250*time.Millisecond {
		t.Errorf("nanosecond duration = %+v (err=%v)", nsDecoded, err)
	}

	voidResp := send(`{"jsonrpc":"2.0","id":"3c","method":"tools/call","params":{"name":"void","arguments":{}}}`)
	voidRes := voidResp["result"].(map[string]any)
	if voidRes["isError"] == true {
		t.Fatalf("unexpected void error: %v", voidRes)
	}
	if voidText := voidRes["content"].([]any)[0].(map[string]any)["text"].(string); voidText != "{}" {
		t.Errorf("void text = %q, want {}", voidText)
	}
	if _, hasSC := voidRes["structuredContent"].(map[string]any); !hasSC {
		t.Errorf("void result must still populate structuredContent object, got %v", voidRes)
	}

	// 5. panicking handler must be recovered and surfaced as MCP tool error.
	panicResp := send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"boom","arguments":{}}}`)
	panicRes := panicResp["result"].(map[string]any)
	if panicRes["isError"] != true {
		t.Fatalf("expected isError=true for panic, got %v", panicRes)
	}
	panicText := panicRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(panicText, "[internal_error]") {
		t.Errorf("expected [internal_error] error text, got %q", panicText)
	}

	// 6. Server stays alive after panic; handler error surfaces as isError=true.
	failResp := send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"fail"}}`)
	failRes := failResp["result"].(map[string]any)
	if failRes["isError"] != true {
		t.Fatalf("expected isError=true for handler error, got %v", failRes)
	}
	failText := failRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(failText, "boom from handler") {
		t.Errorf("expected handler error message, got %q", failText)
	}

	// Close client write side -> clean EOF return from Serve.
	_ = clientToSrvW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve returned unexpected error on EOF: %v", err)
	}
}

func TestServer_MultiPackageAndCustomTools(t *testing.T) {
	desc1, handler1, _ := newTestPackage()
	desc2 := &mvep.PackageDesc{
		Name:        "billing",
		SpecVersion: "v2.0",
		Commands: []mvep.CommandDesc{
			{
				Name:  "GreetCmd", // same alias/group as desc1 to verify prefix disambiguates
				Alias: "greet",
				Group: "social",
				New:   func() any { return &greetCmd{} },
				Fields: []mvep.FieldDesc{
					{Name: "user_name", Type: mvep.FieldString, Required: true},
				},
			},
		},
	}

	srv := NewServer(ServerConfig{Name: "platform", Version: "v9.0"})
	if err := srv.RegisterPackageHandler(desc1, handler1, WithPrefix("p1"), WithInclude("GreetCmd")); err != nil {
		t.Fatalf("register p1: %v", err)
	}
	if err := srv.RegisterRunner(desc2, &testRunner{}, nil, WithPrefix("p2")); err != nil {
		t.Fatalf("register p2: %v", err)
	}
	if err := srv.RegisterTool(Tool{
		Name:        "custom_echo",
		Description: "Echoes raw input",
	}, func(_ context.Context, args json.RawMessage) (*CallToolResult, error) {
		return TextResult("echo:" + string(args)), nil
	}); err != nil {
		t.Fatalf("register custom tool: %v", err)
	}

	// Colliding registration fails atomically without mutating server tools.
	before := len(srv.Tools())
	if err := srv.RegisterPackageHandler(desc1, handler1, WithPrefix("p1"), WithInclude("GreetCmd")); err == nil {
		t.Fatal("expected duplicate tool collision error")
	}
	if len(srv.Tools()) != before {
		t.Errorf("failed registration mutated tools: got %d, want %d", len(srv.Tools()), before)
	}

	// Verify both prefixed MVEP tools and custom tool work.
	for _, tc := range []struct {
		tool string
		args string
		want string
	}{
		{"p1_social_greet", `{"user_name":"A"}`, "hello A"},
		{"p2_social_greet", `{"user_name":"B"}`, "hello B"},
		{"custom_echo", `{"x":1}`, `echo:{"x":1}`},
	} {
		raw, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tc.tool+`","arguments":`+tc.args+`}}`))
		if err != nil {
			t.Fatalf("call %s: %v", tc.tool, err)
		}
		var rpcResp map[string]any
		if err := json.Unmarshal(raw, &rpcResp); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.tool, err)
		}
		text := rpcResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(text, tc.want) {
			t.Errorf("call %s got %q, want substring %q", tc.tool, text, tc.want)
		}
	}
}

func TestServer_ValidationSuggestionsAndProtocolErrors(t *testing.T) {
	_, handler, _ := newTestPackage()
	srv := NewServer(ServerConfig{})
	if err := srv.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatalf("RegisterPackageHandler: %v", err)
	}

	call := func(req string) map[string]any {
		t.Helper()
		raw, err := srv.HandleMessage(context.Background(), []byte(req))
		if err != nil {
			t.Fatalf("HandleMessage: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal %q: %v", raw, err)
		}
		return out
	}

	// camelCase mismatch for snake_case field is rejected with a typo suggestion
	// rather than being silently dropped by encoding/json.
	r := call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"social_greet","arguments":{"userName":"Bob"}}}`)
	res := r["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if res["isError"] != true || !strings.Contains(text, `did you mean "user_name"`) {
		t.Errorf("expected typo suggestion for userName -> user_name, got %v", r)
	}

	// Unknown nested record argument.
	r = call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"social_greet","arguments":{"user_name":"Bob","address":{"city":"NY","extra":true}}}}`)
	res = r["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), `unknown argument "extra" in address`) {
		t.Errorf("expected nested unknown argument error, got %v", r)
	}

	// Invalid duration string returns helpful tool error.
	r = call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"social_greet","arguments":{"user_name":"Bob","timeout":"forever"}}}`)
	res = r["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), `invalid duration "forever"`) {
		t.Errorf("expected invalid duration error, got %v", r)
	}

	// Missing required argument.
	r = call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"social_greet","arguments":{}}}`)
	res = r["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), `missing required argument "user_name"`) {
		t.Errorf("expected missing required argument error, got %v", r)
	}

	// Unknown tool -> JSON-RPC -32602.
	r = call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"does_not_exist"}}`)
	if int(r["error"].(map[string]any)["code"].(float64)) != codeInvalidParams {
		t.Errorf("expected -32602 for unknown tool, got %v", r)
	}

	// Parse error -> -32700.
	r = call(`{not json`)
	if int(r["error"].(map[string]any)["code"].(float64)) != codeParseError {
		t.Errorf("expected -32700 for parse error, got %v", r)
	}

	// Unknown method -> -32601.
	r = call(`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`)
	if int(r["error"].(map[string]any)["code"].(float64)) != codeMethodNotFound {
		t.Errorf("expected -32601 for unknown method, got %v", r)
	}

	// Empty batch -> -32600.
	r = call(`[]`)
	if int(r["error"].(map[string]any)["code"].(float64)) != codeInvalidRequest {
		t.Errorf("expected -32600 for empty batch, got %v", r)
	}
}

func TestServer_BatchHandling(t *testing.T) {
	_, handler, _ := newTestPackage()
	srv := NewServer(ServerConfig{})
	if err := srv.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatalf("RegisterPackageHandler: %v", err)
	}

	// Batch containing one notification and two requests returns two replies.
	batch := `[
		{"jsonrpc":"2.0","method":"notifications/initialized"},
		{"jsonrpc":"2.0","id":1,"method":"ping"},
		{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"social_greet","arguments":{"user_name":"Ada"}}}
	]`
	raw, err := srv.HandleMessage(context.Background(), []byte(batch))
	if err != nil {
		t.Fatalf("HandleMessage batch: %v", err)
	}
	var replies []map[string]any
	if err := json.Unmarshal(raw, &replies); err != nil {
		t.Fatalf("unmarshal batch reply: %v", err)
	}
	if len(replies) != 2 {
		t.Fatalf("expected 2 replies in batch, got %d: %s", len(replies), raw)
	}

	// Notifications-only batch returns nil.
	onlyNotes, err := srv.HandleMessage(context.Background(), []byte(`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`))
	if err != nil {
		t.Fatalf("notifications-only batch: %v", err)
	}
	if len(onlyNotes) != 0 {
		t.Errorf("expected empty reply for notifications-only batch, got %s", onlyNotes)
	}
}

type staticTokenValidator struct{ want string }

func (v staticTokenValidator) Validate(_ context.Context, token string) (any, error) {
	if token != v.want {
		return nil, errors.New("invalid token")
	}
	return "alice", nil
}

func TestServer_AuthBeforeCallAndRedaction(t *testing.T) {
	_, handler, _ := newTestPackage()
	handler.Interceptor = mvep.Chain(
		mvep.RecoveryInterceptor(),
		mvep.AuthInterceptor(staticTokenValidator{want: "secret-123"}),
	)

	// Without token -> unauthorized.
	srvNoAuth := NewServer(ServerConfig{RedactErrors: true})
	if err := srvNoAuth.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatal(err)
	}
	raw, err := srvNoAuth.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"social_greet","arguments":{"user_name":"Alice"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "[unauthorized] command failed") {
		t.Errorf("expected redacted unauthorized error, got %s", raw)
	}

	// With BeforeCall injecting auth header -> succeeds!
	srvWithAuth := NewServer(ServerConfig{
		BeforeCall: func(ctx context.Context, _ string, req *mvep.CmdReq) (context.Context, error) {
			req.WithAuth("secret-123")
			return ctx, nil
		},
	})
	if err := srvWithAuth.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatal(err)
	}
	raw, err = srvWithAuth.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"social_greet","arguments":{"user_name":"Alice"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "hello Alice") {
		t.Errorf("expected authenticated call to succeed, got %s", raw)
	}
}

func TestServer_CancellationAndConcurrency(t *testing.T) {
	_, handler, runner := newTestPackage()
	runner.slowStarted = make(chan struct{})

	srv := NewServer(ServerConfig{})
	if err := srv.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatal(err)
	}

	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ServeStream(ctx, clientToSrvR, srvToClientW)
	}()

	// Start a slow tool call with id 42.
	if _, err := io.WriteString(clientToSrvW, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"slow","arguments":{}}}`+"\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-runner.slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow tool did not start")
	}

	// While slow tool is running, ping still responds concurrently!
	if _, err := io.WriteString(clientToSrvW, `{"jsonrpc":"2.0","id":"fast-ping","method":"ping"}`+"\n"); err != nil {
		t.Fatal(err)
	}

	reader := bufio.NewReader(srvToClientR)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read ping response: %v", err)
	}
	if !strings.Contains(string(line), `"fast-ping"`) {
		t.Fatalf("expected fast-ping response while slow call is blocked, got %s", line)
	}

	// Now send MCP notifications/cancelled for request 42.
	if _, err := io.WriteString(clientToSrvW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":42,"reason":"user aborted"}}`+"\n"); err != nil {
		t.Fatal(err)
	}

	// Wait for the canceled tool's response to arrive.
	line, err = reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read canceled response: %v", err)
	}
	if !strings.Contains(string(line), `"id":42`) {
		t.Errorf("expected response for id 42, got %s", line)
	}
	if !runner.slowCanceled.Load() {
		t.Error("expected slow handler context to be canceled")
	}

	_ = clientToSrvW.Close()
	if err := <-serveDone; err != nil {
		t.Fatalf("ServeStream: %v", err)
	}
}

func TestServer_ServeUnblocksOnContextCancel(t *testing.T) {
	_, handler, _ := newTestPackage()
	srv := NewServer(ServerConfig{})
	if err := srv.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatal(err)
	}

	// Pipe that never writes or closes — simulates idle os.Stdin.
	r, w := io.Pipe()
	defer w.Close()
	var out bytes.Buffer

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStream(ctx, r, &out)
	}()

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStream did not unblock on context cancellation")
	}
}

func TestStreamTransport_FramingGuardsAndRecovery(t *testing.T) {
	_, handler, _ := newTestPackage()
	srv := NewServer(ServerConfig{MaxMessageBytes: 64})
	if err := srv.RegisterPackageHandler(nil, handler); err != nil {
		t.Fatal(err)
	}

	// An oversized line followed by a valid ping should emit an error and stay alive.
	input := strings.Repeat("x", 128) + "\n" + `{"jsonrpc":"2.0","id":7,"method":"ping"}` + "\n"
	var out bytes.Buffer
	if err := srv.ServeStream(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStream: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines (oversized error + ping), got %d: %s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], "-32600") {
		t.Errorf("expected -32600 error on oversized line, got %s", lines[0])
	}
	if !strings.Contains(lines[1], `"id":7`) {
		t.Errorf("expected ping reply after oversized line, got %s", lines[1])
	}

	// Outbound message containing newline is rejected.
	tr := NewStreamTransport(strings.NewReader(""), &out)
	if err := tr.Write(context.Background(), []byte("{\"a\":1}\n{\"b\":2}")); err == nil {
		t.Error("expected error for outbound message with newline")
	}
}
