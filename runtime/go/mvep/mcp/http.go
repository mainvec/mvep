package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/mainvec/mvep/runtime/go/mvep"
)

// MCPProtocolVersionHeader is the HTTP header defined by MCP Streamable HTTP
// (2025-06-18+) carrying the negotiated protocol version on subsequent
// requests.
const MCPProtocolVersionHeader = "MCP-Protocol-Version"

// HTTPConfig configures the Streamable HTTP handler returned by
// Server.HTTPHandler. All fields are optional and zero-value safe.
type HTTPConfig struct {
	// AllowOrigin validates the HTTP Origin header when present to prevent DNS
	// rebinding attacks (required by the MCP Streamable HTTP specification).
	// Requests without an Origin header (CLI tools, curl, native clients) are
	// admitted. When nil, defaults to IsLoopbackOrigin.
	AllowOrigin func(origin string) bool

	// HeaderMapper extracts MVEP CmdReq headers from an inbound HTTP request.
	// Keys in the returned map are unprefixed MVEP header names (e.g. "auth",
	// "request-id"). When nil, defaults to DefaultHTTPHeaderMapper.
	HeaderMapper func(r *http.Request) map[string]string

	// MaxBodyBytes bounds the inbound HTTP request body size.
	// Defaults to ServerConfig.MaxMessageBytes (4 MiB).
	MaxBodyBytes int64
}

// IsLoopbackOrigin reports whether origin is an http or https origin whose
// host is localhost, 127.0.0.1, or ::1 (with any port) and has no path.
func IsLoopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// DefaultHTTPHeaderMapper extracts x-mvep-* headers (stripped of the x-mvep-
// prefix, matching mvep/http_transport.go) and maps Authorization: Bearer
// <token> to "auth" when x-mvep-auth is not already set (matching
// mvep/webview/guard.go).
func DefaultHTTPHeaderMapper(r *http.Request) map[string]string {
	headers := make(map[string]string)
	for k, v := range r.Header {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, mvep.HeaderPrefix) && len(v) > 0 {
			headers[strings.TrimPrefix(lower, mvep.HeaderPrefix)] = v[0]
		}
	}
	if _, hasAuth := headers["auth"]; !hasAuth {
		if authz := r.Header.Get("Authorization"); len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
			token := strings.TrimSpace(authz[7:])
			if token != "" {
				headers["auth"] = token
			}
		}
	}
	return headers
}

// HTTPHandler returns a stateless MCP Streamable HTTP http.Handler that can be
// mounted directly on an mvep/server.Server (`srv.Handle("/mcp", mcpSrv.HTTPHandler())`)
// or any standard http.ServeMux.
//
// Supported methods per MCP Streamable HTTP:
//   - POST: executes a JSON-RPC request, notification, or batch. Returns
//     200 OK with application/json for requests, or 202 Accepted for
//     notifications-only payloads.
//   - DELETE: acknowledges stateless session teardown with 204 No Content.
//   - GET and others: returns 405 Method Not Allowed (server-initiated SSE
//     streams are not used).
func (s *Server) HTTPHandler(cfgs ...HTTPConfig) http.Handler {
	var cfg HTTPConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	if cfg.AllowOrigin == nil {
		cfg.AllowOrigin = IsLoopbackOrigin
	}
	if cfg.HeaderMapper == nil {
		cfg.HeaderMapper = DefaultHTTPHeaderMapper
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = int64(s.cfg.MaxMessageBytes)
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxMessageBytes
	}

	return &httpHandler{
		srv: s,
		cfg: cfg,
	}
}

type httpHandler struct {
	srv *Server
	cfg HTTPConfig
}

func (h *httpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "" {
		w.Header().Add("Vary", "Origin")
		if !h.cfg.AllowOrigin(origin) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Expose-Headers", "MCP-Protocol-Version, Mcp-Session-Id")
	}

	switch r.Method {
	case http.MethodOptions:
		h.handleOptions(w, r, origin != "")
	case http.MethodPost:
		h.handlePost(w, r)
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "POST, DELETE, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *httpHandler) handleOptions(w http.ResponseWriter, r *http.Request, hasOrigin bool) {
	w.Header().Set("Allow", "POST, DELETE, OPTIONS")
	if hasOrigin {
		w.Header().Set("Access-Control-Allow-Methods", "POST, DELETE, OPTIONS")
		allowHeaders := "Content-Type, Accept, Authorization, MCP-Protocol-Version, Mcp-Session-Id, x-mvep-auth, x-mvep-request-id"
		if reqHeaders := strings.TrimSpace(r.Header.Get("Access-Control-Request-Headers")); reqHeaders != "" {
			// Admit any requested x-mvep-* headers alongside the standard MCP headers.
			var extra []string
			for _, part := range strings.Split(reqHeaders, ",") {
				hdr := strings.TrimSpace(part)
				if strings.HasPrefix(strings.ToLower(hdr), mvep.HeaderPrefix) {
					extra = append(extra, hdr)
				}
			}
			if len(extra) > 0 {
				allowHeaders += ", " + strings.Join(extra, ", ")
			}
		}
		w.Header().Set("Access-Control-Allow-Headers", allowHeaders)
		w.Header().Set("Access-Control-Max-Age", "600")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *httpHandler) handlePost(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.cfg.MaxBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	// Validate MCP-Protocol-Version on post-initialization requests. Allow
	// initialize through so newer clients can negotiate down cleanly.
	if protoVer := strings.TrimSpace(r.Header.Get(MCPProtocolVersionHeader)); protoVer != "" {
		if !slices.Contains(SupportedProtocolVersions, protoVer) && !isInitializeRequest(body) {
			http.Error(w, fmt.Sprintf("unsupported %s: %s", MCPProtocolVersionHeader, protoVer), http.StatusBadRequest)
			return
		}
	}

	ctx := r.Context()
	if headers := h.cfg.HeaderMapper(r); len(headers) > 0 {
		ctx = ContextWithHeaders(ctx, headers)
	}

	resp, err := h.srv.HandleMessage(ctx, body)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if len(resp) == 0 {
		// Notification(s) only: MCP Streamable HTTP returns 202 Accepted.
		w.WriteHeader(http.StatusAccepted)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp)
}

func isInitializeRequest(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var req struct {
		Method string `json:"method"`
	}
	return json.Unmarshal(trimmed, &req) == nil && req.Method == "initialize"
}
