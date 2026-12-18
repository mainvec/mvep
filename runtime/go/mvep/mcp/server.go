package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mainvec/mvep/runtime/go/mvep"
	_ "github.com/mainvec/ugo/oencoding/json"
)

// LatestProtocolVersion is the newest MCP protocol version supported by Server
// and returned when a client requests an unsupported version.
const LatestProtocolVersion = "2025-11-25"

// DefaultProtocolVersion is an alias for LatestProtocolVersion.
const DefaultProtocolVersion = LatestProtocolVersion

// SupportedProtocolVersions lists MCP protocol versions accepted during
// initialize negotiation, ordered newest-first.
var SupportedProtocolVersions = []string{
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

// DefaultMaxConcurrentCalls bounds concurrent in-flight tool calls on a single
// stream connection when ServerConfig.MaxConcurrentCalls is zero.
const DefaultMaxConcurrentCalls = 16

// Standard JSON-RPC 2.0 error codes.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

// ServerConfig configures an MCP Server. All fields are optional and zero-value
// safe.
type ServerConfig struct {
	// Name reported in MCP initialize serverInfo. Defaults to the first
	// registered package's Name, or "mvep" if none is set.
	Name string
	// Version reported in MCP initialize serverInfo. Defaults to the first
	// registered package's SpecVersion, or "0.0.0" if none is set.
	Version string
	// Instructions is optional guidance surfaced in the initialize result for
	// MCP clients and LLMs.
	Instructions string
	// BeforeCall runs before each MVEP command tool call is dispatched. Use it
	// to populate req.Headers (e.g. "auth", "request-id"), enrich ctx (e.g.
	// mvep.WithLocalTrust), or block disallowed invocations. Returning a
	// non-nil error rejects the call with an MCP tool error (isError: true).
	BeforeCall func(ctx context.Context, toolName string, req *mvep.CmdReq) (context.Context, error)
	// RedactErrors hides raw handler error messages from MCP callers when true,
	// returning "[<code>] command failed" instead of "[<code>] <message>".
	// Argument validation errors and BeforeCall errors are still returned verbatim.
	RedactErrors bool
	// MaxMessageBytes bounds a single inbound JSON-RPC message (default: 4 MiB).
	MaxMessageBytes int
	// MaxConcurrentCalls bounds concurrent in-flight JSON-RPC requests per
	// stream transport connection (default: 16).
	MaxConcurrentCalls int
}

// ContentBlock is a single content item in a CallToolResult (text, image,
// audio, or resource_link).
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	URI      string `json:"uri,omitempty"`
	Name     string `json:"name,omitempty"`
}

// CallToolResult is the MCP tools/call result payload.
type CallToolResult struct {
	Content           []ContentBlock `json:"content"`
	StructuredContent any            `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
}

// TextResult creates a successful CallToolResult containing plain text.
func TextResult(text string) *CallToolResult {
	return &CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: text}},
	}
}

// ErrorResult creates an MCP tool error result (isError: true).
func ErrorResult(msg string) *CallToolResult {
	return &CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}

type registeredTool struct {
	tool          Tool
	desc          *mvep.PackageDesc
	cmd           *mvep.CommandDesc
	mvepHandler   mvep.CmdHandler
	customHandler ToolHandler
}

// Server exposes one or more MVEP packages (and optional custom tools) as an
// MCP tool server. It is safe for concurrent use across goroutines and HTTP
// requests.
type Server struct {
	cfg ServerConfig

	mu             sync.RWMutex
	defaultName    string
	defaultVersion string
	tools          []Tool
	byName         map[string]*registeredTool
}

// NewServer creates a new MCP server with the given configuration. Register one
// or more MVEP packages via RegisterPackage, RegisterPackageHandler,
// RegisterRunner, RegisterRemote, or custom tools via RegisterTool.
func NewServer(cfg ServerConfig) *Server {
	if cfg.MaxMessageBytes <= 0 {
		cfg.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if cfg.MaxConcurrentCalls <= 0 {
		cfg.MaxConcurrentCalls = DefaultMaxConcurrentCalls
	}
	return &Server{
		cfg:    cfg,
		byName: make(map[string]*registeredTool),
	}
}

// RegisterPackage projects desc into MCP tools and registers them on the
// server, dispatching invocations through handler. Registration is atomic: if
// any command fails schema projection or collides with an existing tool name,
// the server is left unchanged.
func (s *Server) RegisterPackage(desc *mvep.PackageDesc, handler mvep.CmdHandler, opts ...PackageOption) error {
	if desc == nil {
		return errors.New("mcp: package descriptor is nil")
	}
	if handler == nil {
		return errors.New("mcp: command handler is nil")
	}

	entries, err := buildToolIndex(desc, opts...)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, e := range entries {
		if existing, dup := s.byName[e.tool.Name]; dup {
			existingSrc := existing.tool.Name
			if existing.cmd != nil {
				existingSrc = existing.cmd.Name
			}
			return fmt.Errorf("mcp: duplicate tool name %q (already registered for %q, conflicts with %q)", e.tool.Name, existingSrc, e.cmd.Name)
		}
	}

	if s.defaultName == "" && desc.Name != "" {
		s.defaultName = desc.Name
	}
	if s.defaultVersion == "" && desc.SpecVersion != "" {
		s.defaultVersion = desc.SpecVersion
	}

	for _, e := range entries {
		rt := &registeredTool{
			tool:        e.tool,
			desc:        desc,
			cmd:         e.cmd,
			mvepHandler: handler,
		}
		s.tools = append(s.tools, e.tool)
		s.byName[e.tool.Name] = rt
	}
	return nil
}

// RegisterPackageHandler registers an MVEP package backed by an in-process
// *mvep.PackageHandler. If desc is nil and handler.Package implements
// mvep.PackageDescriber (true for all generated packages), desc is obtained
// automatically via Describe().
func (s *Server) RegisterPackageHandler(desc *mvep.PackageDesc, handler *mvep.PackageHandler, opts ...PackageOption) error {
	if handler == nil {
		return errors.New("mcp: package handler is nil")
	}
	if desc == nil {
		if describer, ok := handler.Package.(mvep.PackageDescriber); ok {
			desc = describer.Describe()
		}
	}
	if desc == nil {
		return errors.New("mcp: package descriptor is nil (pass desc explicitly or use a PackageDescriber)")
	}
	return s.RegisterPackage(desc, PackageHandlerDispatcher(handler), opts...)
}

// RegisterRunner registers an MVEP package backed by a CommandRunner and an
// optional interceptor chain (defaulting to mvep.RecoveryInterceptor when nil).
func (s *Server) RegisterRunner(desc *mvep.PackageDesc, runner mvep.CommandRunner, interceptor mvep.CmdInterceptor, opts ...PackageOption) error {
	if desc == nil {
		return errors.New("mcp: package descriptor is nil")
	}
	if runner == nil {
		return errors.New("mcp: command runner is nil")
	}
	return s.RegisterPackage(desc, RunnerDispatcher(desc, runner, interceptor), opts...)
}

// RegisterRemote registers an MVEP package backed by a remote EnvelopeSender
// (such as *client.PackageClient talking to an MVEP daemon over Unix socket or
// HTTP).
func (s *Server) RegisterRemote(desc *mvep.PackageDesc, sender EnvelopeSender, opts ...PackageOption) error {
	if desc == nil {
		return errors.New("mcp: package descriptor is nil")
	}
	if sender == nil {
		return errors.New("mcp: remote sender is nil")
	}
	return s.RegisterPackage(desc, RemoteDispatcher(sender), opts...)
}

// RegisterTool registers a custom hand-written MCP tool alongside MVEP package
// tools. Tool.InputSchema defaults to an empty object schema if nil.
func (s *Server) RegisterTool(tool Tool, handler ToolHandler) error {
	if err := validateToolName(tool.Name); err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	if handler == nil {
		return fmt.Errorf("mcp: tool %q handler is nil", tool.Name)
	}
	if tool.InputSchema == nil {
		tool.InputSchema = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, dup := s.byName[tool.Name]; dup {
		return fmt.Errorf("mcp: duplicate tool name %q", tool.Name)
	}
	s.tools = append(s.tools, tool)
	s.byName[tool.Name] = &registeredTool{
		tool:          tool,
		customHandler: handler,
	}
	return nil
}

// Tools returns a copy of the MCP tools exposed by this server in registration
// order.
func (s *Server) Tools() []Tool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Tool, len(s.tools))
	copy(out, s.tools)
	return out
}

func (s *Server) serverInfo() (name, version string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	name = s.cfg.Name
	if name == "" {
		name = s.defaultName
	}
	if name == "" {
		name = "mvep"
	}
	version = s.cfg.Version
	if version == "" {
		version = s.defaultVersion
	}
	if version == "" {
		version = "0.0.0"
	}
	return name, version
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// HandleMessage processes a single JSON-RPC 2.0 request, notification, or batch
// array and returns the serialized JSON-RPC response, or nil when no response
// should be emitted (notifications only).
func (s *Server) HandleMessage(ctx context.Context, raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: codeParseError, Message: "parse error: empty message"},
		})
	}

	if trimmed[0] == '[' {
		return s.handleBatch(ctx, trimmed)
	}
	return s.handleSingle(ctx, trimmed)
}

func (s *Server) handleBatch(ctx context.Context, raw []byte) ([]byte, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: codeParseError, Message: fmt.Sprintf("parse error: %v", err)},
		})
	}
	if len(items) == 0 {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: codeInvalidRequest, Message: "invalid JSON-RPC 2.0 batch: empty array"},
		})
	}

	replies := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		resp, err := s.handleSingle(ctx, item)
		if err != nil {
			return nil, err
		}
		if len(resp) > 0 {
			replies = append(replies, json.RawMessage(resp))
		}
	}
	if len(replies) == 0 {
		return nil, nil
	}
	return json.Marshal(replies)
}

func (s *Server) handleSingle(ctx context.Context, raw []byte) ([]byte, error) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: codeParseError, Message: fmt.Sprintf("parse error: %v", err)},
		})
	}

	isNotification := len(req.ID) == 0

	if req.JSONRPC != "2.0" || req.Method == "" {
		if isNotification {
			return nil, nil
		}
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: codeInvalidRequest, Message: "invalid JSON-RPC 2.0 request"},
		})
	}

	// JSON-RPC notifications (no id) must never produce a response.
	if isNotification {
		return nil, nil
	}

	switch req.Method {
	case "initialize":
		return s.handleInitialize(req.ID, req.Params)
	case "ping":
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		})
	case "tools/list":
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": s.Tools(),
			},
		})
	case "tools/call":
		return s.handleToolsCall(ctx, req.ID, req.Params)
	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return nil, nil
		}
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: codeMethodNotFound, Message: fmt.Sprintf("method not found: %s", req.Method)},
		})
	}
}

func negotiateProtocolVersion(requested string) string {
	if requested != "" && slices.Contains(SupportedProtocolVersions, requested) {
		return requested
	}
	return LatestProtocolVersion
}

func (s *Server) handleInitialize(id json.RawMessage, params json.RawMessage) ([]byte, error) {
	var requested string
	if len(params) > 0 {
		var p initializeParams
		if err := json.Unmarshal(params, &p); err == nil {
			requested = p.ProtocolVersion
		}
	}

	name, version := s.serverInfo()
	result := map[string]any{
		"protocolVersion": negotiateProtocolVersion(requested),
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    name,
			"version": version,
		},
	}
	if s.cfg.Instructions != "" {
		result["instructions"] = s.cfg.Instructions
	}

	return marshalResponse(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (s *Server) handleToolsCall(ctx context.Context, id json.RawMessage, params json.RawMessage) ([]byte, error) {
	var p callToolParams
	if len(params) == 0 {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: codeInvalidParams, Message: "missing params for tools/call"},
		})
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf("invalid params: %v", err)},
		})
	}
	if p.Name == "" {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: codeInvalidParams, Message: "missing tool name"},
		})
	}

	s.mu.RLock()
	entry, ok := s.byName[p.Name]
	s.mu.RUnlock()
	if !ok {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf("unknown tool: %s", p.Name)},
		})
	}

	args := p.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}

	if entry.customHandler != nil {
		res, err := entry.customHandler(ctx, args)
		if err != nil {
			return marshalResponse(rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Result:  ErrorResult(err.Error()),
			})
		}
		if res == nil {
			res = TextResult("{}")
		}
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  res,
		})
	}

	normalizedArgs, err := validateAndNormalizeArgs(entry.cmd, entry.desc, args)
	if err != nil {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  ErrorResult(err.Error()),
		})
	}

	cmdReq := mvep.NewCmdReq(entry.cmd.Name, normalizedArgs)
	for k, v := range headersFromContext(ctx) {
		cmdReq.Headers[k] = v
	}

	if s.cfg.BeforeCall != nil {
		nextCtx, err := s.cfg.BeforeCall(ctx, p.Name, cmdReq)
		if err != nil {
			return marshalResponse(rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Result:  ErrorResult(err.Error()),
			})
		}
		if nextCtx != nil {
			ctx = nextCtx
		}
	}

	cmdResp := entry.mvepHandler(ctx, cmdReq)
	if cmdResp == nil {
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  ErrorResult("internal error: handler returned nil response"),
		})
	}
	if cmdResp.HasError() {
		msg := cmdResp.Error.Message
		if s.cfg.RedactErrors {
			msg = "command failed"
		}
		return marshalResponse(rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  ErrorResult(fmt.Sprintf("[%s] %s", cmdResp.Error.Code, msg)),
		})
	}

	text := strings.TrimSpace(string(cmdResp.Payload))
	if text == "" || text == "null" {
		text = "{}"
	}
	res := &CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: text}},
	}
	// Populate structuredContent for MCP 2025-06-18+ clients when the payload
	// is a JSON object (always true for MVEP command results, including void
	// commands normalized above from "" / "null" to "{}").
	var structured map[string]any
	if err := json.Unmarshal([]byte(text), &structured); err == nil && structured != nil {
		res.StructuredContent = structured
	}

	return marshalResponse(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  res,
	})
}

func marshalResponse(resp rpcResponse) ([]byte, error) {
	b, err := json.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal response: %w", err)
	}
	return b, nil
}
