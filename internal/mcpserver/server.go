// Package mcpserver is a minimal Model Context Protocol server built on encoding/json only.
//
// Transport: newline-delimited JSON-RPC 2.0 over an io.Reader/io.Writer pair (stdio in
// production). Each message is one line of JSON terminated by "\n" with no embedded newlines,
// which is the MCP stdio transport. Content-Length framing (LSP style) is NOT used.
// Only stdout may carry protocol messages; the server itself never logs.
//
// Supported methods: initialize, notifications/* (ignored), ping, tools/list, tools/call.
// Resources, prompts, sampling and JSON-RPC batches are not implemented. docs/architecture.md §12
// names the official MCP Go SDK; this package deliberately avoids that dependency (see
// docs/tasks.md Decisions) and can be swapped for the SDK later because the tools sit behind
// the Scanner, Recommender and PROpener interfaces.
//
// The package imports only internal/domain and internal/schema (the versioned wire types that
// check_manifests and verify_pr return). Cluster, Prometheus and Git access are injected.
package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Protocol versions this server can speak, newest first. initialize echoes the client's version
// when it is listed here and otherwise answers with the newest.
var supportedVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// JSON-RPC 2.0 error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

// Server serves MCP tool calls. Scanner and Recommender are required; PR may be nil.
type Server struct {
	Name, Version string
	Scanner       Scanner
	Recommender   Recommender
	PR            PROpener
	// Checker and Verifier back the read-only check_manifests and verify_pr tools; nil = the
	// tool is listed but returns a tool error.
	Checker  Checker
	Verifier Verifier
	// AllowPR enables create_rightsizing_pr. When false the tool is still listed
	// (so clients can discover it) but every call returns a tool error.
	AllowPR bool
	// MaxPRs caps a real (non-dry-run) create_rightsizing_pr call: it must name 1..MaxPRs
	// workloads, so it opens at most MaxPRs pull requests. 0 = DefaultMaxPRs.
	MaxPRs int
	// AllocationLabels are the configured costAllocation.labels: savings_summary may group by
	// these keys only (none configured: the group_by argument is not offered).
	AllocationLabels []string
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Serve reads one JSON-RPC message per line from r and writes responses to w until r reaches
// EOF (returns nil) or ctx is cancelled. Requests are handled one at a time, in order.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	br := bufio.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := br.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 {
			if out := s.handle(ctx, line); out != nil {
				if _, err := w.Write(append(out, '\n')); err != nil {
					return fmt.Errorf("write response: %w", err)
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("read request: %w", readErr)
		}
	}
}

// handle processes one message and returns the encoded response, or nil for notifications.
func (s *Server) handle(ctx context.Context, line []byte) []byte {
	if line[0] == '[' {
		return encode(errResponse(nil, codeInvalidRequest, "batch requests are not supported"))
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return encode(errResponse(nil, codeParse, "parse error: "+err.Error()))
	}
	isNotification := len(req.ID) == 0
	if req.JSONRPC != "2.0" || req.Method == "" {
		if isNotification {
			return nil
		}
		return encode(errResponse(req.ID, codeInvalidRequest, `invalid request: want jsonrpc "2.0" and a method`))
	}
	if isNotification {
		return nil // notifications/initialized, notifications/cancelled, ... need no reply
	}

	result, rerr := s.dispatch(ctx, req)
	if rerr != nil {
		return encode(response{JSONRPC: "2.0", ID: req.ID, Error: rerr})
	}
	return encode(response{JSONRPC: "2.0", ID: req.ID, Result: result})
}

func (s *Server) dispatch(ctx context.Context, req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return s.initialize(req.Params)
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return map[string]any{"tools": s.tools()}, nil
	case "tools/call":
		return s.callTool(ctx, req.Params)
	default:
		return nil, &rpcError{Code: codeMethodNotFound, Message: "method not found: " + req.Method}
	}
}

func (s *Server) initialize(params json.RawMessage) (any, *rpcError) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: "invalid initialize params: " + err.Error()}
		}
	}
	version := supportedVersions[0]
	for _, v := range supportedVersions {
		if v == p.ProtocolVersion {
			version = v
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
	}, nil
}

func errResponse(id json.RawMessage, code int, msg string) response {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

// encode marshals a response. Our response types always marshal; on the impossible failure
// we still answer with a JSON-RPC internal error rather than dropping the request.
func encode(r response) []byte {
	b, err := json.Marshal(r)
	if err != nil {
		fallback := `{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal error: encode response"}}`
		return []byte(fallback)
	}
	return b
}
