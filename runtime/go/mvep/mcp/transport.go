package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

// DefaultMaxMessageBytes bounds a single inbound JSON-RPC message read by the
// stream and HTTP transports (4 MiB, matching mvep.DefaultMaxRequestBytes).
const DefaultMaxMessageBytes = 4 << 20

// ErrMessageTooLarge is returned by StreamTransport.Read when an inbound line
// exceeds the configured message size limit.
var ErrMessageTooLarge = errors.New("mcp: message exceeds size limit")

// Transport carries framed JSON-RPC 2.0 messages between an MCP client and a
// Server. Implementations must return io.EOF from Read when the client stream
// closes cleanly.
type Transport interface {
	Read(ctx context.Context) ([]byte, error)
	Write(ctx context.Context, msg []byte) error
	Close() error
}

// Stdio returns a newline-delimited JSON-RPC 2.0 transport over os.Stdin and
// os.Stdout. Callers using Stdio must ensure nothing else writes to os.Stdout
// (direct application logs to os.Stderr).
func Stdio() Transport {
	return NewStreamTransport(os.Stdin, os.Stdout)
}

// ServeStdio runs the MCP JSON-RPC server over os.Stdin and os.Stdout until
// EOF or ctx cancellation. While serving, os.Stdout is redirected to os.Stderr
// so stray fmt.Println calls in handlers or dependencies cannot corrupt the
// JSON-RPC stream; os.Stdout is restored when ServeStdio returns.
func (s *Server) ServeStdio(ctx context.Context) error {
	stdout := os.Stdout
	os.Stdout = os.Stderr
	defer func() { os.Stdout = stdout }()
	return s.ServeStream(ctx, os.Stdin, stdout)
}

// ServeStream runs the MCP JSON-RPC server over r and w until EOF or ctx
// cancellation.
func (s *Server) ServeStream(ctx context.Context, r io.Reader, w io.Writer) error {
	tr := NewStreamTransport(r, w)
	tr.maxMessageBytes = s.cfg.MaxMessageBytes
	return s.Serve(ctx, tr)
}

type readResult struct {
	msg []byte
	err error
}

// Serve runs the JSON-RPC loop over transport until EOF, context cancellation,
// or an unrecoverable transport error. Clean EOF returns nil after all
// in-flight requests finish.
//
// Requests are dispatched concurrently up to ServerConfig.MaxConcurrentCalls,
// writes are serialized by transport.Write, and MCP notifications/cancelled
// messages cancel the matching in-flight request context.
func (s *Server) Serve(ctx context.Context, transport Transport) error {
	if transport == nil {
		return errors.New("mcp: transport is nil")
	}

	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	var (
		inflightMu sync.Mutex
		inflight   = make(map[string]context.CancelFunc)
		wg         sync.WaitGroup
		writeErrMu sync.Mutex
		writeErr   error
	)

	recordWriteErr := func(err error) {
		writeErrMu.Lock()
		if writeErr == nil {
			writeErr = err
		}
		writeErrMu.Unlock()
		cancelServe()
	}

	cancelInflight := func(rawID json.RawMessage) {
		key := canonicalID(rawID)
		if key == "" {
			return
		}
		inflightMu.Lock()
		cancel, ok := inflight[key]
		inflightMu.Unlock()
		if ok {
			cancel()
		}
	}

	// Read in a dedicated goroutine so ctx cancellation unblocks Serve even if
	// the underlying io.Reader (such as os.Stdin) blocks on Read.
	readCh := make(chan readResult, 1)
	go func() {
		for {
			msg, err := transport.Read(serveCtx)
			if err == nil && isCancelNotification(msg, cancelInflight) {
				continue
			}
			select {
			case readCh <- readResult{msg: msg, err: err}:
			case <-serveCtx.Done():
				return
			}
			if err != nil && !errors.Is(err, ErrMessageTooLarge) {
				return
			}
		}
	}()

	sem := make(chan struct{}, s.cfg.MaxConcurrentCalls)

	var loopErr error
loop:
	for {
		select {
		case <-serveCtx.Done():
			loopErr = serveCtx.Err()
			break loop
		case res := <-readCh:
			if res.err != nil {
				if errors.Is(res.err, io.EOF) {
					break loop
				}
				if errors.Is(res.err, ErrMessageTooLarge) {
					errResp, mErr := marshalResponse(rpcResponse{
						JSONRPC: "2.0",
						ID:      json.RawMessage("null"),
						Error:   &rpcError{Code: codeInvalidRequest, Message: res.err.Error()},
					})
					if mErr != nil {
						loopErr = mErr
						break loop
					}
					if wErr := transport.Write(serveCtx, errResp); wErr != nil {
						loopErr = wErr
						break loop
					}
					continue
				}
				loopErr = res.err
				break loop
			}

			// Acquire concurrency slot, remaining responsive to cancellation.
			select {
			case sem <- struct{}{}:
			case <-serveCtx.Done():
				loopErr = serveCtx.Err()
				break loop
			}

			reqCtx, reqCancel := context.WithCancel(serveCtx)
			idKey := extractRequestIDKey(res.msg)
			if idKey != "" {
				inflightMu.Lock()
				inflight[idKey] = reqCancel
				inflightMu.Unlock()
			}

			raw := res.msg
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if idKey != "" {
						inflightMu.Lock()
						delete(inflight, idKey)
						inflightMu.Unlock()
					}
					reqCancel()
					<-sem
				}()

				resp, err := s.HandleMessage(reqCtx, raw)
				if err != nil {
					recordWriteErr(err)
					return
				}
				if len(resp) == 0 {
					return
				}
				// If the individual request was cancelled via notifications/cancelled
				// while the server itself is still running, MCP allows omitting
				// or sending a response; skip writing if the transport context is done.
				if serveCtx.Err() != nil {
					return
				}
				if err := transport.Write(serveCtx, resp); err != nil {
					recordWriteErr(err)
				}
			}()
		}
	}

	wg.Wait()

	writeErrMu.Lock()
	wErr := writeErr
	writeErrMu.Unlock()
	if wErr != nil {
		return wErr
	}
	if loopErr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return loopErr
}

type cancelNotificationParams struct {
	RequestID json.RawMessage `json:"requestId"`
}

func isCancelNotification(raw []byte, onCancel func(json.RawMessage)) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return false
	}
	if len(req.ID) != 0 || req.Method != "notifications/cancelled" {
		return false
	}
	var p cancelNotificationParams
	if err := json.Unmarshal(req.Params, &p); err == nil && len(p.RequestID) > 0 {
		onCancel(p.RequestID)
	}
	return true
}

func extractRequestIDKey(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return ""
	}
	return canonicalID(req.ID)
}

func canonicalID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return string(trimmed)
	}
	return buf.String()
}

// StreamTransport frames one JSON-RPC message per newline over an io.Reader
// and io.Writer. It is safe for concurrent Write calls.
type StreamTransport struct {
	reader          *bufio.Reader
	writer          io.Writer
	mu              sync.Mutex
	maxMessageBytes int
}

// NewStreamTransport creates a newline-delimited JSON-RPC transport backed by
// r and w. Useful for in-process testing over io.Pipe or buffers.
func NewStreamTransport(r io.Reader, w io.Writer) *StreamTransport {
	return &StreamTransport{
		reader:          bufio.NewReaderSize(r, 64*1024),
		writer:          w,
		maxMessageBytes: DefaultMaxMessageBytes,
	}
}

// Read returns the next non-empty JSON-RPC message line from the underlying
// reader, or io.EOF when the stream ends.
func (t *StreamTransport) Read(ctx context.Context) ([]byte, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := t.readLine()
		if err != nil {
			if err == io.EOF && len(line) > 0 {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					return trimmed, nil
				}
			}
			return nil, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		return trimmed, nil
	}
}

func (t *StreamTransport) readLine() ([]byte, error) {
	limit := t.maxMessageBytes
	if limit <= 0 {
		limit = DefaultMaxMessageBytes
	}

	var buf []byte
	for {
		chunk, err := t.reader.ReadSlice('\n')
		if len(buf)+len(chunk) > limit {
			// Drain the rest of the oversized line so subsequent reads align.
			for err == bufio.ErrBufferFull {
				_, err = t.reader.ReadSlice('\n')
			}
			return nil, fmt.Errorf("%w (%d bytes)", ErrMessageTooLarge, limit)
		}
		buf = append(buf, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, err
	}
}

// Write serializes msg followed by a single newline and flushes if the writer
// supports flushing. Embedded newlines in msg are rejected to preserve stdio
// framing.
func (t *StreamTransport) Write(_ context.Context, msg []byte) error {
	if bytes.ContainsAny(msg, "\r\n") {
		return fmt.Errorf("mcp: outbound JSON-RPC message must not contain newlines")
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	out := make([]byte, len(msg)+1)
	copy(out, msg)
	out[len(msg)] = '\n'
	if _, err := t.writer.Write(out); err != nil {
		return err
	}
	if f, ok := t.writer.(interface{ Flush() error }); ok {
		return f.Flush()
	}
	return nil
}

// Close is a no-op for StreamTransport; callers own closing the underlying
// streams when appropriate.
func (t *StreamTransport) Close() error {
	return nil
}
