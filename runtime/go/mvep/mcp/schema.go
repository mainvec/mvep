package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mainvec/mvep/runtime/go/mvep"
)

// SchemasFromPackage projects a PackageDesc into deterministic MCP Tool
// definitions. It returns an error if desc is nil, if any exposed command
// produces an invalid or colliding tool name, or if any field uses an unmapped
// FieldType.
func SchemasFromPackage(desc *mvep.PackageDesc, opts ...PackageOption) ([]Tool, error) {
	entries, err := buildToolIndex(desc, opts...)
	if err != nil {
		return nil, err
	}
	tools := make([]Tool, len(entries))
	for i, e := range entries {
		tools[i] = e.tool
	}
	return tools, nil
}

type toolEntry struct {
	tool Tool
	cmd  *mvep.CommandDesc
}

func buildToolIndex(desc *mvep.PackageDesc, opts ...PackageOption) ([]toolEntry, error) {
	if desc == nil {
		return nil, errors.New("mcp: package descriptor is nil")
	}
	cfg := defaultPackageConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	hiddenGroups := buildHiddenGroupSet(desc.Groups)
	entries := make([]toolEntry, 0, len(desc.Commands))
	seen := make(map[string]string, len(desc.Commands))

	for i := range desc.Commands {
		cmd := &desc.Commands[i]
		if !shouldExposeCommand(cmd, &cfg, hiddenGroups) {
			continue
		}

		name := cfg.namer(cmd)
		if name == "" {
			return nil, fmt.Errorf("mcp: command %q produced an empty tool name", cmd.Name)
		}
		if cfg.prefix != "" {
			name = cfg.prefix + "_" + name
		}
		if err := validateToolName(name); err != nil {
			return nil, fmt.Errorf("mcp: command %q: %w", cmd.Name, err)
		}
		if prev, dup := seen[name]; dup {
			return nil, fmt.Errorf("mcp: duplicate tool name %q for commands %q and %q", name, prev, cmd.Name)
		}
		seen[name] = cmd.Name

		inputSchema, err := buildObjectSchema(cmd.Fields, desc, map[string]bool{}, true)
		if err != nil {
			return nil, fmt.Errorf("mcp: command %q: %w", cmd.Name, err)
		}

		var outputSchema map[string]any
		if cfg.outputSchema && cmd.Result != nil {
			outputSchema, err = buildObjectSchema(cmd.Result.Fields, desc, map[string]bool{}, false)
			if err != nil {
				return nil, fmt.Errorf("mcp: command %q result: %w", cmd.Name, err)
			}
		}

		tool := Tool{
			Name:         name,
			Description:  cmd.Desc,
			InputSchema:  inputSchema,
			OutputSchema: outputSchema,
		}
		if cfg.customizer != nil {
			cfg.customizer(cmd, &tool)
			if err := validateToolName(tool.Name); err != nil {
				return nil, fmt.Errorf("mcp: command %q after customizer: %w", cmd.Name, err)
			}
			if tool.Name != name {
				if prev, dup := seen[tool.Name]; dup {
					return nil, fmt.Errorf("mcp: duplicate tool name %q for commands %q and %q", tool.Name, prev, cmd.Name)
				}
				delete(seen, name)
				seen[tool.Name] = cmd.Name
			}
		}

		entries = append(entries, toolEntry{
			tool: tool,
			cmd:  cmd,
		})
	}
	return entries, nil
}

func buildHiddenGroupSet(groups []mvep.GroupDesc) map[string]bool {
	hidden := make(map[string]bool)
	for _, g := range groups {
		if g.Hidden {
			hidden[strings.Trim(g.Path, "/")] = true
		}
	}
	return hidden
}

func isGroupHidden(groupPath string, hidden map[string]bool) bool {
	if len(hidden) == 0 || groupPath == "" {
		return false
	}
	p := strings.Trim(groupPath, "/")
	for p != "" {
		if hidden[p] {
			return true
		}
		idx := strings.LastIndex(p, "/")
		if idx < 0 {
			break
		}
		p = p[:idx]
	}
	return false
}

func shouldExposeCommand(cmd *mvep.CommandDesc, cfg *packageConfig, hiddenGroups map[string]bool) bool {
	if !cfg.includeHidden && isGroupHidden(cmd.Group, hiddenGroups) {
		return false
	}
	if len(cfg.include) > 0 && !cfg.include[cmd.Name] {
		return false
	}
	if cfg.exclude[cmd.Name] {
		return false
	}
	if cfg.filter != nil && !cfg.filter(cmd) {
		return false
	}
	return true
}

// buildObjectSchema builds a JSON Schema object for a field slice.
// When strict is true (command inputs), additionalProperties is false and
// required fields are listed. When strict is false (command outputs),
// required and additionalProperties are omitted because Go's omitempty tags
// omit zero-valued fields on the wire.
func buildObjectSchema(fields []mvep.FieldDesc, desc *mvep.PackageDesc, visited map[string]bool, strict bool) (map[string]any, error) {
	props := make(map[string]any, len(fields))
	var required []string

	for i := range fields {
		f := &fields[i]
		propSchema, err := buildFieldSchema(f, desc, visited, strict)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", f.Name, err)
		}
		props[f.Name] = propSchema
		if strict && f.Required {
			required = append(required, f.Name)
		}
	}

	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if strict {
		schema["additionalProperties"] = false
		if len(required) > 0 {
			schema["required"] = required
		}
	}
	return schema, nil
}

func buildFieldSchema(f *mvep.FieldDesc, desc *mvep.PackageDesc, visited map[string]bool, strict bool) (map[string]any, error) {
	elem, err := buildScalarOrCompositeSchema(f, desc, visited, strict)
	if err != nil {
		return nil, err
	}

	if f.Repeated {
		arr := map[string]any{
			"type":  "array",
			"items": elem,
		}
		if f.Desc != "" {
			arr["description"] = f.Desc
		}
		return arr, nil
	}

	if f.Desc != "" {
		if existing, ok := elem["description"].(string); ok && existing != "" {
			elem["description"] = f.Desc + " (" + existing + ")"
		} else {
			elem["description"] = f.Desc
		}
	}
	return elem, nil
}

func buildScalarOrCompositeSchema(f *mvep.FieldDesc, desc *mvep.PackageDesc, visited map[string]bool, strict bool) (map[string]any, error) {
	switch f.Type {
	case mvep.FieldString:
		return map[string]any{"type": "string"}, nil
	case mvep.FieldBool:
		return map[string]any{"type": "boolean"}, nil
	case mvep.FieldInt32, mvep.FieldInt64, mvep.FieldSint32:
		return map[string]any{"type": "integer"}, nil
	case mvep.FieldUint32:
		return map[string]any{"type": "integer", "minimum": 0}, nil
	case mvep.FieldFloat, mvep.FieldDouble:
		return map[string]any{"type": "number"}, nil
	case mvep.FieldBytes:
		return map[string]any{"type": "string", "format": "byte", "description": "base64-encoded bytes"}, nil
	case mvep.FieldTimestamp:
		return map[string]any{"type": "string", "format": "date-time"}, nil
	case mvep.FieldDuration:
		if strict {
			// Inputs accept Go duration strings (e.g. "5s", "500ms") as well as
			// integer nanoseconds, normalized to int64 nanoseconds before Go JSON decode.
			return map[string]any{"type": "string", "description": "duration string (e.g. '5s', '500ms', '1m30s')"}, nil
		}
		// Outputs reflect Go's encoding/json serialization of time.Duration (int64 nanoseconds).
		return map[string]any{"type": "integer", "description": "duration in nanoseconds"}, nil
	case mvep.FieldUUID:
		return map[string]any{"type": "string", "format": "uuid"}, nil
	case mvep.FieldMap:
		// FieldDesc does not carry map value types, so maps stay permissive.
		return map[string]any{"type": "object"}, nil
	case mvep.FieldRecord:
		return buildRecordSchema(f, desc, visited, strict)
	default:
		return nil, fmt.Errorf("unsupported field type %d", f.Type)
	}
}

func buildRecordSchema(f *mvep.FieldDesc, desc *mvep.PackageDesc, visited map[string]bool, strict bool) (map[string]any, error) {
	if f.Ref == nil {
		return map[string]any{"type": "object"}, nil
	}

	recName := f.Ref.Name
	if recName != "" && visited[recName] {
		// Cycle guard for self-referential records: terminate with an open object.
		return map[string]any{"type": "object"}, nil
	}

	var fields []mvep.FieldDesc
	if f.Ref.Fields != nil {
		fields = f.Ref.Fields
	} else if recName != "" {
		if rec, ok := desc.Record(recName); ok {
			fields = rec.Fields
		}
	}
	if fields == nil {
		return map[string]any{"type": "object"}, nil
	}

	nextVisited := make(map[string]bool, len(visited)+1)
	for k, v := range visited {
		nextVisited[k] = v
	}
	if recName != "" {
		nextVisited[recName] = true
	}
	return buildObjectSchema(fields, desc, nextVisited, strict)
}

const maxValidateDepth = 64

// validateAndNormalizeArgs enforces strict key and required-field checks
// against the command descriptor before dispatching, and normalizes
// LLM-friendly inputs (such as Go duration strings like "5s" for FieldDuration
// fields) into the wire JSON format expected by Go's encoding/json.
//
// Keys must match the exact property names advertised in InputSchema (which
// match the generated Go struct json:"..." tags). If a caller sends a key that
// only differs in casing/underscores (e.g. "userName" vs "user_name"), it is
// rejected with a suggestion instead of being silently dropped by encoding/json.
func validateAndNormalizeArgs(cmd *mvep.CommandDesc, desc *mvep.PackageDesc, payload []byte) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object: %w", err)
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	changed, err := validateAndNormalizeFields(obj, cmd.Fields, desc, "", 0)
	if err != nil {
		return nil, err
	}
	if !changed {
		return payload, nil
	}
	normalized, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("failed to re-encode normalized arguments: %w", err)
	}
	return normalized, nil
}

func validateAndNormalizeFields(obj map[string]json.RawMessage, fields []mvep.FieldDesc, desc *mvep.PackageDesc, path string, depth int) (bool, error) {
	if depth > maxValidateDepth {
		return false, fmt.Errorf("arguments exceed maximum nesting depth of %d", maxValidateDepth)
	}

	exact := make(map[string]*mvep.FieldDesc, len(fields))
	byNorm := make(map[string]string, len(fields))
	for i := range fields {
		exact[fields[i].Name] = &fields[i]
		byNorm[normalizeKey(fields[i].Name)] = fields[i].Name
	}

	var changed bool
	present := make(map[string]bool, len(obj))
	for key, raw := range obj {
		f, ok := exact[key]
		if !ok {
			suggestion := ""
			if canonical, near := byNorm[normalizeKey(key)]; near {
				suggestion = fmt.Sprintf(" (did you mean %q?)", canonical)
			}
			if path != "" {
				return false, fmt.Errorf("unknown argument %q in %s%s", key, strings.TrimSuffix(path, "."), suggestion)
			}
			return false, fmt.Errorf("unknown argument %q%s", key, suggestion)
		}
		if len(raw) > 0 && string(raw) != "null" {
			present[key] = true
		}
		if string(raw) == "null" {
			continue
		}
		switch f.Type {
		case mvep.FieldDuration:
			updated, didChange, err := normalizeDurationValue(raw, f.Repeated, path+key)
			if err != nil {
				return false, err
			}
			if didChange {
				obj[key] = updated
				changed = true
			}
		case mvep.FieldRecord:
			if f.Ref != nil {
				updated, didChange, err := validateAndNormalizeRecord(raw, f, desc, path+key, depth+1)
				if err != nil {
					return false, err
				}
				if didChange {
					obj[key] = updated
					changed = true
				}
			}
		}
	}

	for i := range fields {
		f := &fields[i]
		if f.Required && !present[f.Name] {
			if path != "" {
				return false, fmt.Errorf("missing required argument %q in %s", f.Name, strings.TrimSuffix(path, "."))
			}
			return false, fmt.Errorf("missing required argument %q", f.Name)
		}
	}
	return changed, nil
}

func normalizeDurationValue(raw json.RawMessage, repeated bool, fieldPath string) (json.RawMessage, bool, error) {
	if repeated {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return raw, false, nil // let decoder produce type error
		}
		var changed bool
		for i, elem := range arr {
			if string(elem) == "null" {
				continue
			}
			updated, didChange, err := normalizeDurationScalar(elem, fieldPath)
			if err != nil {
				return nil, false, err
			}
			if didChange {
				arr[i] = updated
				changed = true
			}
		}
		if !changed {
			return raw, false, nil
		}
		b, err := json.Marshal(arr)
		return b, true, err
	}
	return normalizeDurationScalar(raw, fieldPath)
}

func normalizeDurationScalar(raw json.RawMessage, fieldPath string) (json.RawMessage, bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return raw, false, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, false, fmt.Errorf("invalid duration for argument %q: %w", fieldPath, err)
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return nil, false, fmt.Errorf("invalid duration %q for argument %q: %w (use e.g. \"5s\", \"500ms\", \"1m30s\")", s, fieldPath, err)
	}
	return json.RawMessage(strconv.FormatInt(int64(d), 10)), true, nil
}

func validateAndNormalizeRecord(raw json.RawMessage, f *mvep.FieldDesc, desc *mvep.PackageDesc, path string, depth int) (json.RawMessage, bool, error) {
	var refFields []mvep.FieldDesc
	if f.Ref.Fields != nil {
		refFields = f.Ref.Fields
	} else if rec, ok := desc.Record(f.Ref.Name); ok {
		refFields = rec.Fields
	}
	if len(refFields) == 0 {
		return raw, false, nil
	}

	if f.Repeated {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return raw, false, nil // let the decoder produce a type mismatch error
		}
		var changed bool
		for i, elem := range arr {
			updated, didChange, err := validateAndNormalizeRecordObject(elem, refFields, desc, path, depth)
			if err != nil {
				return nil, false, err
			}
			if didChange {
				arr[i] = updated
				changed = true
			}
		}
		if !changed {
			return raw, false, nil
		}
		b, err := json.Marshal(arr)
		return b, true, err
	}
	return validateAndNormalizeRecordObject(raw, refFields, desc, path, depth)
}

func validateAndNormalizeRecordObject(raw json.RawMessage, refFields []mvep.FieldDesc, desc *mvep.PackageDesc, path string, depth int) (json.RawMessage, bool, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw, false, nil
	}
	changed, err := validateAndNormalizeFields(obj, refFields, desc, path+".", depth)
	if err != nil {
		return nil, false, err
	}
	if !changed {
		return raw, false, nil
	}
	b, err := json.Marshal(obj)
	return b, true, err
}

func normalizeKey(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "_", "")
}
