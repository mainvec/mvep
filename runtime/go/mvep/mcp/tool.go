// Package mcp exposes MVEP packages (described by *mvep.PackageDesc) as a
// Model Context Protocol (MCP) tool server with zero extra dependencies.
//
// A Server supports registering one or more MVEP packages backed by either
// in-process handlers (mvep.PackageHandler / mvep.CommandRunner), remote
// MVEP daemons (EnvelopeSender, satisfied by *client.PackageClient), or
// custom hand-written tools. It can be served over stdio/streams (ServeStdio,
// ServeStream) or mounted as a Streamable HTTP endpoint (HTTPHandler) on an
// existing mvep/server or standard http.ServeMux.
package mcp

import (
	"fmt"
	"strings"

	"github.com/mainvec/mvep/runtime/go/mvep"
)

// Tool is an MCP tool definition emitted by tools/list.
type Tool struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolAnnotations carries optional MCP behavior hints for clients and LLMs.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// BoolPtr is a convenience helper for setting pointer fields in ToolAnnotations.
func BoolPtr(v bool) *bool { return &v }

// ToolNamer derives the MCP tool name for a CommandDesc. Returned names must
// be non-empty, valid across MCP clients and LLM providers ([a-zA-Z0-9_-],
// <= 64 chars), and unique across all tools on a Server; collisions are
// rejected at registration.
type ToolNamer func(cmd *mvep.CommandDesc) string

// DefaultToolNamer produces a flat, LLM-friendly snake_case tool name from a
// CommandDesc. The leaf name is cmd.Alias when set, or snake_case(cmd.Name)
// otherwise. When cmd.Group is non-empty, its "/"-separated segments are
// prefixed with underscores (e.g. group "server/tls" + alias "rotate" becomes
// "server_tls_rotate").
func DefaultToolNamer(cmd *mvep.CommandDesc) string {
	leaf := cmd.Alias
	if leaf == "" {
		leaf = toSnake(cmd.Name)
	}
	group := strings.Trim(cmd.Group, "/")
	if group == "" {
		return leaf
	}
	prefix := strings.ReplaceAll(group, "/", "_")
	return prefix + "_" + leaf
}

// DescriptorNameToolNamer uses the descriptor's canonical CommandDesc.Name
// verbatim (e.g. "StartServerCmd"), matching the wire identity used by
// Package.InstanceOf and `mvep exec`/`send`.
func DescriptorNameToolNamer(cmd *mvep.CommandDesc) string {
	return cmd.Name
}

// PackageOption configures how a PackageDesc's commands are projected into MCP
// tools in SchemasFromPackage and Server.Register*.
type PackageOption func(*packageConfig)

type packageConfig struct {
	namer         ToolNamer
	prefix        string
	filter        func(*mvep.CommandDesc) bool
	include       map[string]bool
	exclude       map[string]bool
	includeHidden bool
	outputSchema  bool
	customizer    func(*mvep.CommandDesc, *Tool)
}

func defaultPackageConfig() packageConfig {
	return packageConfig{
		namer:        DefaultToolNamer,
		outputSchema: true,
	}
}

// WithToolNamer overrides how CommandDesc entries are mapped to MCP tool names.
// Passing nil restores DefaultToolNamer.
func WithToolNamer(fn ToolNamer) PackageOption {
	return func(c *packageConfig) {
		if fn == nil {
			c.namer = DefaultToolNamer
			return
		}
		c.namer = fn
	}
}

// WithPrefix prepends prefix + "_" to every tool name generated for a package
// (e.g. WithPrefix("billing") turns "list" into "billing_list"). Useful when
// registering multiple MVEP packages on one MCP Server.
func WithPrefix(prefix string) PackageOption {
	return func(c *packageConfig) {
		c.prefix = strings.TrimRight(prefix, "_")
	}
}

// WithFilter includes only commands for which fn returns true. If multiple
// filters are provided, the last one wins.
func WithFilter(fn func(*mvep.CommandDesc) bool) PackageOption {
	return func(c *packageConfig) {
		c.filter = fn
	}
}

// WithInclude restricts exposure to commands whose canonical CommandDesc.Name
// is in cmdNames.
func WithInclude(cmdNames ...string) PackageOption {
	return func(c *packageConfig) {
		if c.include == nil {
			c.include = make(map[string]bool, len(cmdNames))
		}
		for _, n := range cmdNames {
			c.include[n] = true
		}
	}
}

// WithExclude hides commands whose canonical CommandDesc.Name is in cmdNames.
func WithExclude(cmdNames ...string) PackageOption {
	return func(c *packageConfig) {
		if c.exclude == nil {
			c.exclude = make(map[string]bool, len(cmdNames))
		}
		for _, n := range cmdNames {
			c.exclude[n] = true
		}
	}
}

// WithIncludeHidden controls whether commands belonging to a hidden GroupDesc
// (or whose ancestor group is hidden) are exposed as MCP tools. Defaults to
// false so hidden groups stay hidden from LLM clients.
func WithIncludeHidden(include bool) PackageOption {
	return func(c *packageConfig) {
		c.includeHidden = include
	}
}

// WithOutputSchema controls whether Tool.OutputSchema is populated from
// CommandDesc.Result. Defaults to true.
func WithOutputSchema(enabled bool) PackageOption {
	return func(c *packageConfig) {
		c.outputSchema = enabled
	}
}

// WithToolCustomizer runs fn on each generated Tool before registration,
// allowing callers to set Title, Annotations (readOnlyHint, destructiveHint,
// etc.), or tweak descriptions.
func WithToolCustomizer(fn func(cmd *mvep.CommandDesc, tool *Tool)) PackageOption {
	return func(c *packageConfig) {
		c.customizer = fn
	}
}

// maxToolNameLen enforces the strictest major LLM provider limit (OpenAI /
// ChatGPT and Anthropic cap tool names at 64 chars with [a-zA-Z0-9_-]).
const maxToolNameLen = 64

func validateToolName(name string) error {
	if name == "" {
		return fmt.Errorf("tool name must not be empty")
	}
	if len(name) > maxToolNameLen {
		return fmt.Errorf("tool name %q exceeds maximum length of %d", name, maxToolNameLen)
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		valid := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-'
		if !valid {
			return fmt.Errorf("tool name %q contains invalid character %q (allowed: a-z, A-Z, 0-9, '_', '-')", name, ch)
		}
	}
	return nil
}

// toSnake converts CamelCase (including acronyms like HTTP, UUID) to snake_case.
func toSnake(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				prev := runes[i-1]
				prevLowerOrDigit := (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9')
				prevUpper := prev >= 'A' && prev <= 'Z'
				nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
				if prevLowerOrDigit || (prevUpper && nextLower) {
					b.WriteByte('_')
				}
			}
			b.WriteRune(r + 32)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
