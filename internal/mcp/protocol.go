// Package mcp implements the Glyphoxa Model Context Protocol (MCP) server over
// Streamable HTTP at /mcp (ADR-0028 amendment, #731).
//
// Authentication reuses campaign-scoped machine tokens (Authorization: Bearer
// glx_..., #729) and never reads browser session cookies. Every tool enforces
// its explicit token scope (kg:read, kg:write, map:write, recap:read,
// glyphoxa:read, cast:write, campaign:write, session:write) and the token's
// visibility boundary (gm vs player), matching the web app's privacy
// guarantees.
package mcp

import (
	"encoding/json"
	"slices"
)

const (
	// DefaultProtocolVersion is returned when the client asks for a version we
	// do not explicitly list.
	DefaultProtocolVersion = "2025-03-26"

	serverName    = "glyphoxa"
	serverVersion = "1.0.0"
)

var supportedProtocolVersions = []string{
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

func negotiateProtocolVersion(requested string) string {
	if slices.Contains(supportedProtocolVersions, requested) {
		return requested
	}
	return DefaultProtocolVersion
}

// Standard JSON-RPC 2.0 error codes.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (r jsonRPCRequest) isNotification() bool {
	return len(r.ID) == 0
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type initializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    serverCapabilities `json:"capabilities"`
	ServerInfo      implementationInfo `json:"serverInfo"`
}

type serverCapabilities struct {
	Tools *toolsCapability `json:"tools,omitempty"`
}

type toolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

type implementationInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ToolDefinition is one MCP tool descriptor returned by tools/list.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type listToolsResult struct {
	Tools []ToolDefinition `json:"tools"`
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ContentBlock is one MCP content entry inside CallToolResult.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CallToolResult is the MCP tools/call result envelope.
type CallToolResult struct {
	Content           []ContentBlock `json:"content"`
	StructuredContent any            `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
}

func toolJSONResult(v any) CallToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return toolErrorResult("failed to encode tool response")
	}
	return CallToolResult{
		Content:           []ContentBlock{{Type: "text", Text: string(b)}},
		StructuredContent: v,
	}
}

func toolErrorResult(msg string) CallToolResult {
	return CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}
