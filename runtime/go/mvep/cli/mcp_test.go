package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/mainvec/mvep/runtime/go/mvep"
	"github.com/mainvec/mvep/runtime/go/mvep/mcp"
	ugocli "github.com/mainvec/ugo/cli"
)

type mcpEchoCmd struct {
	Message string `json:"message,omitempty"`
}

type mcpEchoCmdResult struct {
	Echoed string `json:"echoed,omitempty"`
}

type mcpFailCmd struct{}
type mcpFailCmdResult struct{}

type mcpPanicCmd struct{}
type mcpPanicCmdResult struct{}

type mcpTestExecutor struct {
	preHookSaw string
}

func (e *mcpTestExecutor) Run(_ context.Context, cmd any) (any, error) {
	switch c := cmd.(type) {
	case *mcpEchoCmd:
		return &mcpEchoCmdResult{Echoed: c.Message + e.preHookSaw}, nil
	case *mcpFailCmd:
		return nil, &ErrorCode{Code: "unauthorized", Message: "token expired", Err: errors.New("401")}
	case *mcpPanicCmd:
		panic("boom")
	default:
		return nil, errors.New("unknown")
	}
}

func newMCPTestDesc() *mvep.PackageDesc {
	return &mvep.PackageDesc{
		Name:        "clitest",
		SpecVersion: "v0.9.0",
		Groups: []mvep.GroupDesc{
			{Path: "secret", Name: "secret", Hidden: true},
		},
		Commands: []mvep.CommandDesc{
			{
				Name:  "EchoCmd",
				Alias: "echo",
				Desc:  "Echo text",
				New:   func() any { return &mcpEchoCmd{} },
				Fields: []mvep.FieldDesc{
					{
						Name: "message", Type: mvep.FieldString, Required: true,
						Ptr: func(c any) any { return &c.(*mcpEchoCmd).Message },
					},
				},
				Result: &mvep.ResultDesc{
					Name: "EchoCmdResult",
					New:  func() any { return &mcpEchoCmdResult{} },
					Fields: []mvep.FieldDesc{
						{Name: "echoed", Type: mvep.FieldString},
					},
				},
			},
			{
				Name:  "FailCmd",
				Alias: "fail",
				Desc:  "Return structured error code",
				New:   func() any { return &mcpFailCmd{} },
				Result: &mvep.ResultDesc{
					Name: "FailCmdResult",
					New:  func() any { return &mcpFailCmdResult{} },
				},
			},
			{
				Name:  "PanicCmd",
				Alias: "panic",
				Group: "secret",
				Desc:  "Hidden panicking command",
				New:   func() any { return &mcpPanicCmd{} },
				Result: &mvep.ResultDesc{
					Name: "PanicCmdResult",
					New:  func() any { return &mcpPanicCmdResult{} },
				},
			},
		},
	}
}

func TestMvepMCP_RoundTripHooksAndErrorCodes(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	ex := &mcpTestExecutor{}
	app := New(
		newMCPTestDesc(),
		ex,
		WithStdin(inR),
		WithMCPServerConfig(mcp.ServerConfig{Instructions: "CLI MCP test"}),
		WithMCPOptions(mcp.WithIncludeHidden(true)),
	)
	app.AddPreHook(func(ctx *ugocli.Context, cmd any) error {
		// Verify hook output is routed to stderr rather than corrupting MCP stdout.
		_, _ = io.WriteString(ctx, "hook-log\n")
		ex.preHookSaw = ":hooked"
		return nil
	})

	done := make(chan error, 1)
	go func() {
		done <- app.RunWithIO(context.Background(), []string{"mvep", "mcp"}, outW, &stderr)
	}()

	reader := bufio.NewReader(outR)
	send := func(msg string) map[string]any {
		t.Helper()
		if _, err := io.WriteString(inW, msg+"\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(line, &out); err != nil {
			t.Fatalf("unmarshal %q: %v", line, err)
		}
		return out
	}

	// initialize
	initResp := send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	initRes := initResp["result"].(map[string]any)
	if initRes["instructions"] != "CLI MCP test" {
		t.Errorf("instructions = %v", initRes["instructions"])
	}

	// tools/call happy path + pre-hook ran without corrupting stdout.
	callResp := send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"message":"hi"}}}`)
	callRes := callResp["result"].(map[string]any)
	if callRes["isError"] == true {
		t.Fatalf("unexpected error: %v", callRes)
	}
	sc := callRes["structuredContent"].(map[string]any)
	if sc["echoed"] != "hi:hooked" {
		t.Errorf("structuredContent = %v", sc)
	}
	if !strings.Contains(stderr.String(), "hook-log") {
		t.Errorf("expected hook output redirected to stderr, got %q", stderr.String())
	}

	// *cli.ErrorCode preserves its stable MVEP error code.
	failResp := send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"fail","arguments":{}}}`)
	failRes := failResp["result"].(map[string]any)
	failText := failRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if failRes["isError"] != true || !strings.Contains(failText, "[unauthorized] token expired") {
		t.Errorf("expected [unauthorized] token expired, got %v", failRes)
	}

	// Panic inside executor is recovered and returned as [internal_error].
	panicResp := send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"secret_panic","arguments":{}}}`)
	panicRes := panicResp["result"].(map[string]any)
	panicText := panicRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if panicRes["isError"] != true || !strings.Contains(panicText, "[internal_error]") {
		t.Errorf("expected [internal_error], got %v", panicRes)
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("RunWithIO: %v", err)
	}
}

func TestMvepMCP_RejectsPositionalArgs(t *testing.T) {
	app := New(newMCPTestDesc(), &mcpTestExecutor{})
	var stdout, stderr bytes.Buffer
	if err := app.RunWithIO(context.Background(), []string{"mvep", "mcp", "extra"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for positional argument to mvep mcp")
	}
}
