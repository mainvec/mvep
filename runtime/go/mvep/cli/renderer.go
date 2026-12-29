package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/mainvec/mvep/runtime/go/mvep"
)

// Renderer renders a command result to the given writer. The default renderer
// prints a human-readable representation; a JSON renderer marshals the result.
// Implementors swap the renderer via App.SetRenderer (T14).
type Renderer func(w io.Writer, result any)

// defaultRenderer prints the result using fmt, which is a reasonable
// human-readable default for struct types (they format with their field
// names). T14's plan calls for a "default human renderer plus --output=json";
// the --output flag is the implementor's to add via App.Root().
// PersistentFlags(), and the renderer switch happens in the custom renderer.
func defaultRenderer(w io.Writer, result any) {
	if result == nil {
		return
	}
	fmt.Fprintln(w, result)
}

// jsonRenderer (T5) marshals a command result as JSON to the writer. It is
// selected by --mvep-output json in the shared tail.
func jsonRenderer(w io.Writer, result any) {
	if result == nil {
		return
	}
	b, err := json.Marshal(result)
	if err != nil {
		fmt.Fprintln(w, err)
		return
	}
	w.Write(b)
}

// renderJSONError (T5) serializes an error as {"error":{"code":...,"message":...}}
// using mvep.ErrorInfo, shaped exactly like a CmdResp.Error. This runs at
// RunWithIO so parse, usage, required-flag, dispatch, and execution errors are
// all covered uniformly, and so a failed exec is parseable by the same consumer
// that parses a send record's CmdResp.Error.
func renderJSONError(w io.Writer, err error) {
	info := mvep.ErrorInfo{Message: err.Error()}
	var ec *ErrorCode
	if errors.As(err, &ec) {
		info.Code = ec.Code
	} else if isUsageError(err) {
		info.Code = "invalid_request"
	} else {
		info.Code = "command_error"
	}
	out := struct {
		Error mvep.ErrorInfo `json:"error"`
	}{Error: info}
	b, _ := json.Marshal(out)
	w.Write(b)
}

// SetRenderer replaces the default result renderer. The implementor uses this
// to switch between text and JSON output (e.g. based on a --output flag they
// added via App.Root().PersistentFlags()).
func (a *App) SetRenderer(r Renderer) { a.renderer = r }

// ExitCode maps a command error to a process exit code. The mapping keys on
// error-code classes, not HTTP statuses, so it is scriptable and honest:
//
//	0 — success (nil error)
//	2 — usage (unknown local command, invalid arguments or flags, missing required flags)
//	3 — not-found (remote http_404)
//	4 — auth (unauthorized, forbidden, http_401, http_403)
//	1 — all other execution errors
//
// One wrinkle: PackageHandler.executeCmd collapses every runner error to
// command_error, so classes 3 and 4 only surface for pre-dispatch failures
// (interceptor rejections, unknown command names); the common in-command
// failure lands in class 1.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}

	// *ErrorCode carries the wire error code (http_<status> for remote;
	// absent for local). Classify by code prefix.
	var ec *ErrorCode
	if errors.As(err, &ec) {
		return exitCodeForCode(ec.Code)
	}

	if isUsageError(err) {
		return 2
	}

	// Everything else is a generic execution error → exit 1.
	return 1
}

// exitCodeForCode maps a wire error code to an exit-code class.
func exitCodeForCode(code string) int {
	switch {
	case strings.HasPrefix(code, "http_404"):
		return 3 // not-found
	case strings.HasPrefix(code, "http_401"), strings.HasPrefix(code, "http_403"):
		return 4 // auth
	default:
		return 1 // other execution error (http_500, command_error, etc.)
	}
}

// usageError marks argument errors raised by the CLI itself. An executor
// can return similar messages without making them usage errors.
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

func usageErrorf(format string, args ...any) error {
	return usageError{fmt.Errorf(format, args...)}
}

func isUsageError(err error) bool {
	var usage usageError
	return errors.As(err, &usage)
}

func isFlagParseError(err error) bool {
	// ugo returns flag.FlagSet.Parse errors directly. The flag package
	// has no exported error type for these diagnostics.
	msg := err.Error()
	return strings.HasPrefix(msg, "flag provided but not defined: -") ||
		strings.HasPrefix(msg, "flag needs an argument: -") ||
		strings.HasPrefix(msg, "bad flag syntax: -") ||
		strings.HasPrefix(msg, "invalid boolean flag ") ||
		(strings.HasPrefix(msg, `invalid boolean value "`) && strings.Contains(msg, `" for -`)) ||
		(strings.HasPrefix(msg, `invalid value "`) && strings.Contains(msg, `" for flag -`))
}
