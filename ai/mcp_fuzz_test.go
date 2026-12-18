package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

func fuzzMCPClient(t *testing.T, toolsBody, callBody []byte, sse bool) *MCPClient {
	t.Helper()
	transport := fuzzRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return nil, err
		}
		var req rpcRequest
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			return fuzzHTTPResponse(http.StatusBadRequest, "application/json", []byte(`{"error":{"code":-32700,"message":"bad request"}}`)), nil
		}
		switch req.Method {
		case "initialize":
			result, _ := jsonx.Marshal(map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "fuzz", "version": "1"},
			})
			body, _ := jsonx.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
			resp := fuzzHTTPResponse(http.StatusOK, "application/json", body)
			resp.Header.Set("Mcp-Session-Id", "sess-1")
			return resp, nil
		case "notifications/initialized":
			return fuzzHTTPResponse(http.StatusAccepted, "", nil), nil
		case "tools/list":
			ct := "application/json"
			if sse {
				ct = "text/event-stream"
			}
			return fuzzHTTPResponse(http.StatusOK, ct, toolsBody), nil
		case "tools/call":
			ct := "application/json"
			if sse {
				ct = "text/event-stream"
			}
			return fuzzHTTPResponse(http.StatusOK, ct, callBody), nil
		default:
			body, _ := jsonx.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: jsonx.RawMessage("null")})
			return fuzzHTTPResponse(http.StatusOK, "application/json", body), nil
		}
	})
	client, err := NewMCPClient(MCPConfig{
		Name:       "fuzz",
		URL:        "http://127.0.0.1:1/mcp",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	return client
}

func mcpResponseError(err error, allowToolError bool) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrMCPProtocol) {
		return true
	}
	var rpcErr *MCPError
	if errors.As(err, &rpcErr) {
		return true
	}
	return allowToolError && errors.Is(err, ErrMCPToolError)
}

type mcpFlowResult struct {
	tools    []MCPTool
	toolsErr error
	out      string
	callErr  error
}

func runMCPFlow(t *testing.T, toolsBody, callBody []byte, sse bool) mcpFlowResult {
	t.Helper()
	client := fuzzMCPClient(t, toolsBody, callBody, sse)
	ctx := context.Background()
	initResult, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize with canned server response failed: %v", err)
	}
	if initResult.ProtocolVersion != "2025-06-18" || !client.Initialized() || client.SessionID() != "sess-1" {
		t.Fatalf("unexpected initialize state: result=%+v initialized=%v session=%q", initResult, client.Initialized(), client.SessionID())
	}
	tools, toolsErr := client.Tools(ctx)
	if toolsErr != nil {
		if !mcpResponseError(toolsErr, false) {
			t.Fatalf("Tools returned unexpected error type: %v", toolsErr)
		}
	} else {
		for i, tool := range tools {
			if tool.Name == "" {
				t.Fatalf("Tools returned empty tool name at %d", i)
			}
			if i > 0 && tools[i-1].Name > tool.Name {
				t.Fatalf("Tools not sorted: %q before %q", tools[i-1].Name, tool.Name)
			}
			if len(tool.InputSchema) > 0 && !tool.InputSchema.IsValid() {
				t.Fatalf("Tools returned invalid InputSchema: %q", tool.InputSchema)
			}
			asTool := tool.AsTool("srv")
			if asTool.Name == "" || !asTool.Schema.IsValid() || asTool.Permission != ToolPermission("srv", tool.Name) {
				t.Fatalf("AsTool(%+v) = %+v", tool, asTool)
			}
		}
	}
	out, callErr := client.CallTool(ctx, "remote", jsonx.RawMessage(`{"q":1}`))
	if callErr != nil && !mcpResponseError(callErr, true) {
		t.Fatalf("CallTool returned unexpected error type: %v", callErr)
	}
	if (callErr == nil || errors.Is(callErr, ErrMCPToolError)) && out == "" {
		t.Fatalf("CallTool returned empty output without protocol error (err=%v)", callErr)
	}
	return mcpFlowResult{tools: tools, toolsErr: toolsErr, out: out, callErr: callErr}
}

func errorSignature(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("%T:%s", err, err.Error())
}

func assertMCPFlowDeterministic(t *testing.T, toolsBody, callBody []byte, sse bool) {
	t.Helper()
	first := runMCPFlow(t, toolsBody, callBody, sse)
	second := runMCPFlow(t, toolsBody, callBody, sse)
	if !reflect.DeepEqual(first.tools, second.tools) ||
		errorSignature(first.toolsErr) != errorSignature(second.toolsErr) ||
		first.out != second.out ||
		errorSignature(first.callErr) != errorSignature(second.callErr) {
		t.Fatalf("MCP flow not deterministic:\nfirst = tools=%+v toolsErr=%v out=%q callErr=%v\nsecond= tools=%+v toolsErr=%v out=%q callErr=%v",
			first.tools, first.toolsErr, first.out, first.callErr,
			second.tools, second.toolsErr, second.out, second.callErr)
	}
}

func FuzzMCPJSONRPCResponses(f *testing.F) {
	f.Add(
		[]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"b","description":"B","inputSchema":{"type":"object"}},{"name":"a","inputSchema":"bad"}]}}`),
		[]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"hello"},{"type":"image","data":"abc","mimeType":"image/png"}],"isError":false}}`),
	)
	f.Add(
		[]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"","inputSchema":{}},{"name":"f","inputSchema":null}]}}`),
		[]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"failed"}],"isError":true}}`),
	)
	f.Add(
		[]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"method not found","data":{"detail":"x"}}}`),
		[]byte(`{"jsonrpc":"2.0","id":3,"error":{"code":-32000,"message":""}}`),
	)
	f.Add(
		[]byte(`{"jsonrpc":"2.0","id":999,"result":{"tools":[]}}`),
		[]byte(`{"jsonrpc":"2.0","id":999,"result":{"content":[]}}`),
	)
	f.Add(
		[]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"a","inputSchema":{"type":"object"}}]}}`),
		[]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":[]}}`),
	)
	f.Add([]byte(`{`), []byte(`not json`))
	f.Add([]byte(`{}`), []byte(`null`))
	f.Fuzz(func(t *testing.T, toolsBody, callBody []byte) {
		if len(toolsBody) > 128<<10 || len(callBody) > 128<<10 {
			return
		}
		assertMCPFlowDeterministic(t, toolsBody, callBody, false)
	})
}

func FuzzMCPServerSSEResponses(f *testing.F) {
	f.Add(
		[]byte("data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[{\"name\":\"b\",\"inputSchema\":{\"type\":\"object\"}},{\"name\":\"a\"}]}}\n\n"),
		[]byte("data: {\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"hello\"}]}}\n\n"),
	)
	f.Add(
		[]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[]}}\ndata: extra\n\n"),
		[]byte("data: {\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"failed\"}],\"isError\":true}}\n\n"),
	)
	f.Add(
		[]byte("data: {\"jsonrpc\":\"2.0\",\"id\":999,\"result\":{\"tools\":[]}}\n\n"),
		[]byte("data: [DONE]\n\n"),
	)
	f.Add(
		[]byte("data: not-json\n\n"),
		[]byte(": keepalive\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":3,\"error\":{\"code\":-1,\"message\":\"x\"}}\n\n"),
	)
	f.Add([]byte(""), []byte(""))
	f.Fuzz(func(t *testing.T, toolsBody, callBody []byte) {
		if len(toolsBody) > 128<<10 || len(callBody) > 128<<10 {
			return
		}
		assertMCPFlowDeterministic(t, toolsBody, callBody, true)
	})
}

func TestMCPDecodeSSEResponseBounds(t *testing.T) {
	body := []byte("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n\n")
	result, err := decodeSSEResponse(bytes.NewReader(body), 1)
	if err != nil {
		t.Fatalf("decodeSSEResponse: %v", err)
	}
	if !result.IsValid() {
		t.Fatalf("result is not valid JSON: %q", result)
	}
	if _, err := decodeSSEResponse(bytes.NewReader([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":null}\n\n")), 1); !errors.Is(err, ErrMCPProtocol) {
		t.Fatalf("decodeSSEResponse mismatch error = %v, want ErrMCPProtocol", err)
	}
}

func TestMCPClientHonorsCanceledContext(t *testing.T) {
	client := fuzzMCPClient(t, []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`), []byte(`{"jsonrpc":"2.0","id":2,"result":{"content":[]}}`), false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Initialize(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Initialize canceled error = %v, want context.Canceled", err)
	}
	if _, err := client.Tools(ctx); !errors.Is(err, ErrMCPNotInitialized) {
		t.Fatalf("Tools before init error = %v, want ErrMCPNotInitialized", err)
	}
	if _, err := client.CallTool(ctx, "remote", jsonx.RawMessage(`{}`)); !errors.Is(err, ErrMCPNotInitialized) {
		t.Fatalf("CallTool before init error = %v, want ErrMCPNotInitialized", err)
	}
}
