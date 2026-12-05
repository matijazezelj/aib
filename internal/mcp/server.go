// Package mcp serves the asset graph to coding agents over the Model Context
// Protocol (stdio transport, newline-delimited JSON-RPC 2.0). It is read-only:
// agents can look at the infrastructure but not scan or change it.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// ProtocolVersion is the MCP revision this server speaks.
const ProtocolVersion = "2025-06-18"

// DefaultMaxOutput caps a single tool result, so one call can't flood an agent's context.
const DefaultMaxOutput = 48 * 1024

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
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

// Server is an MCP server over a set of tools.
type Server struct {
	name, version string
	tools         []Tool
	byName        map[string]Tool
	maxOutput     int
	mu            sync.Mutex // serialises writes
}

// Tool is one MCP tool.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Handler     func(ctx context.Context, args json.RawMessage) (any, error)
}

// NewServer returns a server exposing tools.
func NewServer(name, version string, tools []Tool) *Server {
	s := &Server{name: name, version: version, tools: tools, byName: map[string]Tool{}, maxOutput: DefaultMaxOutput}
	for _, t := range tools {
		s.byName[t.Name] = t
	}
	return s
}

// Serve reads requests from in and writes responses to out until in closes or ctx ends.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			s.write(out, response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		resp, ok := s.handle(ctx, req)
		if ok {
			s.write(out, resp)
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (s *Server) write(out io.Writer, r response) {
	b, err := json.Marshal(r)
	if err != nil {
		b, _ = json.Marshal(response{JSONRPC: "2.0", ID: r.ID, Error: &rpcError{-32603, "encoding response: " + err.Error()}})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = out.Write(append(b, '\n'))
}

// handle returns the response and whether one should be sent (notifications get none).
func (s *Server) handle(ctx context.Context, req request) (response, bool) {
	isNotification := len(req.ID) == 0
	resp := response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": negotiateVersion(req.Params),
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": s.name, "version": s.version},
			"instructions": "Read-only view of the infrastructure asset graph built by AIB from IaC " +
				"(Terraform, Kubernetes, Ansible, Compose, CloudFormation, Pulumi). Start with stats, " +
				"then audit / spof for risks and impact for the blast radius of a change. Ids come from nodes.",
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		list := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			list = append(list, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": t.InputSchema,
				"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
			})
		}
		resp.Result = map[string]any{"tools": list}
	case "tools/call":
		resp.Result = s.callTool(ctx, req.Params)
	default:
		if isNotification || strings.HasPrefix(req.Method, "notifications/") {
			return resp, false
		}
		resp.Error = &rpcError{-32601, "method not found: " + req.Method}
	}
	if isNotification {
		return resp, false
	}
	return resp, true
}

func negotiateVersion(params json.RawMessage) string {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	switch p.ProtocolVersion {
	case "2024-11-05", "2025-03-26", "2025-06-18":
		return p.ProtocolVersion
	}
	return ProtocolVersion
}

func (s *Server) callTool(ctx context.Context, params json.RawMessage) map[string]any {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return toolError("invalid params: " + err.Error())
	}
	t, ok := s.byName[p.Name]
	if !ok {
		return toolError("unknown tool: " + p.Name)
	}
	if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
		p.Arguments = json.RawMessage("{}")
	}
	v, err := t.Handler(ctx, p.Arguments)
	if err != nil {
		return toolError(err.Error())
	}
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return toolError("encoding result: " + err.Error())
	}
	if len(b) > s.maxOutput {
		// Never cut JSON mid-value: tell the agent to narrow the query instead.
		b, _ = json.Marshal(map[string]any{
			"truncated": true,
			"error":     fmt.Sprintf("result is %d bytes, over the %d byte cap; narrow the query with filters or a smaller limit", len(b), s.maxOutput),
		})
		return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}, "isError": true}
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}}
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": msg}}, "isError": true}
}
