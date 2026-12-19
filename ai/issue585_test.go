package ai

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
	"github.com/KomeiDiSanXian/remilia/v2/internal/leaktest"
)

type mcpPrimitiveHandler func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any)

func startIssue585MCPClient(t *testing.T, cfg MCPConfig, handler mcpPrimitiveHandler) (*MCPClient, *httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	var headers map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			t.Errorf("decode MCP request: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		for key, want := range headers {
			if got := r.Header.Get(key); got != want {
				t.Errorf("request %s header %s = %q, want %q", req.Method, key, got, want)
				http.Error(w, "header mismatch", http.StatusUnauthorized)
				return
			}
		}
		if req.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "issue585-session")
			writeMCPJSONRPC(w, req.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "prompts": map[string]any{}},
				"serverInfo":      map[string]any{"name": "issue585", "version": "1"},
			}, nil)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if handler == nil {
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "method not found"})
			return
		}
		handler(w, r, req.ID, req.Method, req.Params)
	}))
	t.Cleanup(server.Close)
	if cfg.Name == "" {
		cfg.Name = "srv"
	}
	if cfg.URL == "" {
		cfg.URL = server.URL
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Second
	}
	headers = cfg.Headers
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	return client, server, &requests
}

func TestMCPClientResourcesAndPromptsPaginationReadAndGet585(t *testing.T) {
	leaktest.Check(t)
	const secret = "ISSUE585-CONTENT-SECRET"
	ctx := context.Background()
	var promptArgs map[string]any
	client, _, _ := startIssue585MCPClient(t, MCPConfig{
		Headers:          map[string]string{"Authorization": "Bearer " + secret},
		MaxResourceBytes: 4096,
		MaxResourceLines: 50,
		MaxPromptBytes:   4096,
		MaxPromptLines:   50,
	}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
		cursor, _ := params["cursor"].(string)
		switch method {
		case "resources/list":
			switch cursor {
			case "":
				writeMCPJSONRPC(w, id, map[string]any{
					"nextCursor": "res-page-2",
					"resources": []any{
						map[string]any{"uri": "docs://b", "name": "beta", "description": "desc " + secret},
						map[string]any{"uri": "docs://a", "name": "alpha", "title": "Alpha", "mimeType": "text/plain", "size": 12},
					},
				}, nil)
			case "res-page-2":
				writeMCPJSONRPC(w, id, map[string]any{
					"resources": []any{
						map[string]any{"uri": "docs://a", "name": "duplicate"},
						map[string]any{"uri": "docs://c", "name": "gamma"},
					},
				}, nil)
			default:
				t.Errorf("unexpected resources/list cursor %q", cursor)
				writeMCPJSONRPC(w, id, map[string]any{"resources": []any{}}, nil)
			}
		case "resources/templates/list":
			switch cursor {
			case "":
				writeMCPJSONRPC(w, id, map[string]any{
					"nextCursor": "tpl-page-2",
					"resourceTemplates": []any{
						map[string]any{"uriTemplate": "docs://{id}", "name": "single", "description": "tpl " + secret},
					},
				}, nil)
			case "tpl-page-2":
				writeMCPJSONRPC(w, id, map[string]any{
					"resourceTemplates": []any{
						map[string]any{"uriTemplate": "docs://collection/{name}", "name": "collection"},
						map[string]any{"uriTemplate": "docs://{id}", "name": "duplicate"},
					},
				}, nil)
			default:
				t.Errorf("unexpected templates cursor %q", cursor)
			}
		case "resources/read":
			uri, _ := params["uri"].(string)
			if uri == "docs://blob" {
				writeMCPJSONRPC(w, id, map[string]any{"contents": []any{
					map[string]any{"uri": uri, "mimeType": "image/png", "blob": base64.StdEncoding.EncodeToString([]byte("png"))},
				}}, nil)
				return
			}
			writeMCPJSONRPC(w, id, map[string]any{"contents": []any{
				map[string]any{"uri": uri, "mimeType": "text/plain", "text": "resource " + uri + " secret=" + secret},
			}}, nil)
		case "prompts/list":
			switch cursor {
			case "":
				writeMCPJSONRPC(w, id, map[string]any{
					"nextCursor": "prompt-page-2",
					"prompts": []any{
						map[string]any{
							"name":        "b",
							"description": "prompt " + secret,
							"arguments": []any{
								map[string]any{"name": "topic", "description": "topic arg", "required": true},
								map[string]any{"name": "style"},
							},
						},
					},
				}, nil)
			case "prompt-page-2":
				writeMCPJSONRPC(w, id, map[string]any{
					"prompts": []any{map[string]any{"name": "a"}, map[string]any{"name": "b"}},
				}, nil)
			default:
				t.Errorf("unexpected prompts/list cursor %q", cursor)
			}
		case "prompts/get":
			promptArgs, _ = params["arguments"].(map[string]any)
			topic, _ := promptArgs["topic"].(string)
			writeMCPJSONRPC(w, id, map[string]any{
				"description": "rendered " + secret,
				"messages": []any{
					map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "topic=" + topic + " secret=" + secret}},
					map[string]any{"role": "assistant", "content": map[string]any{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString([]byte("img"))}},
				},
			}, nil)
		default:
			writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32601, "message": "unknown"})
		}
	})

	resources, err := client.Resources(ctx)
	if err != nil {
		t.Fatalf("Resources: %v", err)
	}
	if len(resources) != 3 || resources[0].URI != "docs://a" || resources[0].Name != "alpha" ||
		resources[1].URI != "docs://b" || resources[2].URI != "docs://c" {
		t.Fatalf("resources = %+v", resources)
	}
	if strings.Contains(resources[1].Description, secret) || !strings.Contains(resources[1].Description, "[REDACTED]") {
		t.Fatalf("resource description not redacted: %q", resources[1].Description)
	}
	templates, err := client.ResourceTemplates(ctx)
	if err != nil {
		t.Fatalf("ResourceTemplates: %v", err)
	}
	if len(templates) != 2 || templates[0].URITemplate != "docs://collection/{name}" || templates[1].URITemplate != "docs://{id}" {
		t.Fatalf("templates = %+v", templates)
	}
	if strings.Contains(templates[1].Description, secret) || !strings.Contains(templates[1].Description, "[REDACTED]") {
		t.Fatalf("template description not redacted: %q", templates[1].Description)
	}
	read, err := client.ReadResource(ctx, "docs://a")
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	if len(read.Contents) != 1 || strings.Contains(read.Contents[0].Text, secret) || !strings.Contains(read.Contents[0].Text, "[REDACTED]") {
		t.Fatalf("read resource = %+v", read)
	}
	blobRead, err := client.ReadResource(ctx, "docs://blob")
	if err != nil {
		t.Fatalf("ReadResource blob: %v", err)
	}
	blobRendered := RenderMCPResourceContents(blobRead.Contents, 1024)
	if strings.Contains(blobRendered, base64.StdEncoding.EncodeToString([]byte("png"))) || blobRendered != "[binary image/png 3 bytes]" {
		t.Fatalf("blob rendered = %q", blobRendered)
	}

	prompts, err := client.Prompts(ctx)
	if err != nil {
		t.Fatalf("Prompts: %v", err)
	}
	if len(prompts) != 2 || prompts[0].Name != "a" || prompts[1].Name != "b" || len(prompts[1].Arguments) != 2 {
		t.Fatalf("prompts = %+v", prompts)
	}
	if strings.Contains(prompts[1].Description, secret) || !strings.Contains(prompts[1].Description, "[REDACTED]") {
		t.Fatalf("prompt description not redacted: %q", prompts[1].Description)
	}
	promptResult, err := client.GetPrompt(ctx, "b", map[string]string{"topic": "oss", "style": "short"})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if promptArgs["topic"] != "oss" || promptArgs["style"] != "short" {
		t.Fatalf("prompt args sent = %+v", promptArgs)
	}
	if len(promptResult.Messages) != 2 || strings.Contains(promptResult.Description, secret) || !strings.Contains(promptResult.Description, "[REDACTED]") {
		t.Fatalf("prompt result = %+v", promptResult)
	}
	if strings.Contains(promptResult.Messages[0].Content.Text, secret) || !strings.Contains(promptResult.Messages[0].Content.Text, "topic=oss") {
		t.Fatalf("prompt message = %+v", promptResult.Messages[0])
	}
	rendered, err := RenderMCPPromptMessages(promptResult)
	if err != nil {
		t.Fatalf("RenderMCPPromptMessages: %v", err)
	}
	if strings.Contains(rendered, secret) || !strings.Contains(rendered, "[user]") || !strings.Contains(rendered, "[assistant]") ||
		!strings.Contains(rendered, "topic=oss") || !strings.Contains(rendered, "[image content omitted]") {
		t.Fatalf("rendered prompt = %q", rendered)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMCPClientResourcePromptBoundsMalformedAndRedaction585(t *testing.T) {
	ctx := context.Background()
	t.Run("resource cursor loop and page bounds", func(t *testing.T) {
		t.Run("loop", func(t *testing.T) {
			var calls atomic.Int32
			client, _, _ := startIssue585MCPClient(t, MCPConfig{}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
				calls.Add(1)
				writeMCPJSONRPC(w, id, map[string]any{"resources": []any{}, "nextCursor": "same"}, nil)
			})
			_, err := client.Resources(ctx)
			if !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "cursor loop") {
				t.Fatalf("cursor loop error = %v", err)
			}
			if calls.Load() > 2 {
				t.Fatalf("cursor loop calls = %d, want <=2", calls.Load())
			}
		})
		t.Run("pages", func(t *testing.T) {
			var calls atomic.Int32
			client, _, _ := startIssue585MCPClient(t, MCPConfig{}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
				n := calls.Add(1)
				writeMCPJSONRPC(w, id, map[string]any{
					"resources":  []any{map[string]any{"uri": fmt.Sprintf("docs://r/%d", n), "name": "r"}},
					"nextCursor": fmt.Sprintf("c%d", n),
				}, nil)
			})
			_, err := client.Resources(ctx)
			if !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) || !strings.Contains(err.Error(), "page count") {
				t.Fatalf("page limit error = %v", err)
			}
			if calls.Load() != maxMCPResourcePages {
				t.Fatalf("page requests = %d, want %d", calls.Load(), maxMCPResourcePages)
			}
		})
		t.Run("count", func(t *testing.T) {
			client, _, _ := startIssue585MCPClient(t, MCPConfig{}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
				writeMCPJSONRPC(w, id, map[string]any{"resources": []any{
					map[string]any{"uri": "docs://a", "name": "a"},
					map[string]any{"uri": "docs://b", "name": "b"},
					map[string]any{"uri": "docs://c", "name": "c"},
				}}, nil)
			})
			client.resourceLimits.maxResources = 2
			if _, err := client.Resources(ctx); !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) {
				t.Fatalf("count limit error = %v", err)
			}
		})
	})

	t.Run("resource malformed metadata", func(t *testing.T) {
		var mode atomic.Int32
		client, _, _ := startIssue585MCPClient(t, MCPConfig{}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
			var result map[string]any
			switch mode.Load() {
			case 0:
				result = map[string]any{"resources": "not-array"}
			case 1:
				result = map[string]any{"resources": []any{map[string]any{"uri": "", "name": "a"}}}
			case 2:
				result = map[string]any{"resources": []any{map[string]any{"uri": "data:text/plain,x", "name": "a"}}}
			case 3:
				result = map[string]any{"resources": []any{map[string]any{"uri": "docs://a", "name": ""}}}
			case 4:
				result = map[string]any{"resources": []any{map[string]any{"uri": "docs://a", "name": "a", "description": strings.Repeat("x", 4097)}}}
			case 5:
				result = map[string]any{"resources": []any{map[string]any{"uri": "docs://a", "name": "a", "size": -1}}}
			case 6:
				result = map[string]any{"resources": []any{}, "nextCursor": 123}
			case 7:
				result = map[string]any{"resources": []any{
					map[string]any{"uri": "docs://a", "name": "a"},
					map[string]any{"uri": "docs://b", "name": "b"},
					map[string]any{"uri": "docs://c", "name": "c"},
				}}
			}
			writeMCPJSONRPC(w, id, result, nil)
		})
		client.resourceLimits.maxResources = 2
		wantLimit := map[int32]bool{4: true, 7: true}
		for i := int32(0); i <= 7; i++ {
			mode.Store(i)
			_, err := client.Resources(ctx)
			if !errors.Is(err, ErrMCPProtocol) {
				t.Fatalf("case %d error = %v, want ErrMCPProtocol", i, err)
			}
			if wantLimit[i] != errors.Is(err, ErrMCPLimit) {
				t.Fatalf("case %d ErrMCPLimit=%v want %v (err=%v)", i, errors.Is(err, ErrMCPLimit), wantLimit[i], err)
			}
		}
	})

	t.Run("template malformed and loop", func(t *testing.T) {
		var mode atomic.Int32
		var calls atomic.Int32
		client, _, _ := startIssue585MCPClient(t, MCPConfig{}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
			calls.Add(1)
			var result map[string]any
			switch mode.Load() {
			case 0:
				result = map[string]any{"resourceTemplates": []any{map[string]any{"uriTemplate": "docs://{id", "name": "bad"}}}
			case 1:
				result = map[string]any{"resourceTemplates": []any{map[string]any{"uriTemplate": "data:{x}", "name": "bad"}}}
			case 2:
				result = map[string]any{"resourceTemplates": []any{map[string]any{"uriTemplate": "docs://{id}", "name": ""}}}
			case 3:
				result = map[string]any{"resourceTemplates": []any{}, "nextCursor": "loop"}
			}
			mode.Store(3)
			writeMCPJSONRPC(w, id, result, nil)
		})
		for i := int32(0); i <= 2; i++ {
			mode.Store(i)
			if _, err := client.ResourceTemplates(ctx); !errors.Is(err, ErrMCPProtocol) {
				t.Fatalf("template case %d error = %v", i, err)
			}
		}
		mode.Store(3)
		calls.Store(0)
		if _, err := client.ResourceTemplates(ctx); !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "cursor loop") {
			t.Fatalf("template cursor loop error = %v", err)
		}
		if calls.Load() > 2 {
			t.Fatalf("template loop calls = %d", calls.Load())
		}
	})

	t.Run("resource read bounds malformed and redaction", func(t *testing.T) {
		const secret = "READ-SECRET"
		client, _, _ := startIssue585MCPClient(t, MCPConfig{
			Headers:          map[string]string{"Authorization": "Bearer " + secret},
			MaxResourceBytes: 16,
			MaxResourceLines: 3,
		}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
			if method == "resources/read" {
				uri, _ := params["uri"].(string)
				write := func(result any, rpcErr any) { writeMCPJSONRPC(w, id, result, rpcErr) }
				switch uri {
				case "docs://ok":
					write(map[string]any{"contents": []any{map[string]any{"uri": uri, "text": "ok"}}}, nil)
				case "docs://redact":
					write(map[string]any{"contents": []any{map[string]any{"uri": uri, "text": "v=" + secret}}}, nil)
				case "docs://big":
					write(map[string]any{"contents": []any{map[string]any{"uri": uri, "text": strings.Repeat("x", 17)}}}, nil)
				case "docs://lines":
					write(map[string]any{"contents": []any{map[string]any{"uri": uri, "text": "1\n2\n3\n4"}}}, nil)
				case "docs://empty":
					write(map[string]any{"contents": []any{}}, nil)
				case "docs://baduri":
					write(map[string]any{"contents": []any{map[string]any{"uri": "data:x", "text": "a"}}}, nil)
				case "docs://both":
					write(map[string]any{"contents": []any{map[string]any{"uri": uri, "text": "a", "blob": "YQ=="}}}, nil)
				case "docs://badblob":
					write(map[string]any{"contents": []any{map[string]any{"uri": uri, "blob": "%%%"}}}, nil)
				case "docs://bigblob":
					write(map[string]any{"contents": []any{
						map[string]any{"uri": uri, "blob": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 17)))},
					}}, nil)
				case "docs://wrong":
					write(map[string]any{"contents": "bad"}, nil)
				case "docs://error":
					write(nil, map[string]any{"code": -32000, "message": "read failed " + secret, "data": map[string]any{"header": "Bearer " + secret}})
				default:
					write(nil, map[string]any{"code": -32601, "message": "unknown"})
				}
			}
		})
		if result, err := client.ReadResource(ctx, "docs://ok"); err != nil || result.Contents[0].Text != "ok" {
			t.Fatalf("ReadResource ok = (%+v, %v)", result, err)
		}
		redacted, err := client.ReadResource(ctx, "docs://redact")
		if err != nil || strings.Contains(redacted.Contents[0].Text, secret) || !strings.Contains(redacted.Contents[0].Text, "[REDACTED]") {
			t.Fatalf("ReadResource redaction = (%+v, %v)", redacted, err)
		}
		limitCases := []string{"docs://big", "docs://lines", "docs://bigblob"}
		for _, uri := range limitCases {
			if _, err := client.ReadResource(ctx, uri); !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) {
				t.Fatalf("%s error = %v, want protocol+limit", uri, err)
			}
		}
		for _, uri := range []string{"docs://empty", "docs://baduri", "docs://both", "docs://badblob", "docs://wrong"} {
			if _, err := client.ReadResource(ctx, uri); !errors.Is(err, ErrMCPProtocol) {
				t.Fatalf("%s error = %v, want protocol", uri, err)
			}
		}
		if _, err := client.ReadResource(ctx, "javascript:alert(1)"); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("forbidden scheme error = %v", err)
		}
		_, err = client.ReadResource(ctx, "docs://error")
		var mcpErr *MCPError
		if !errors.As(err, &mcpErr) {
			t.Fatalf("rpc error = %v, want *MCPError", err)
		}
		for _, text := range []string{err.Error(), mcpErr.Error(), string(mcpErr.Data)} {
			if strings.Contains(text, secret) || !strings.Contains(text, "[REDACTED]") {
				t.Fatalf("error not redacted: %q", text)
			}
		}
	})

	t.Run("prompt argument validation before request", func(t *testing.T) {
		var calls atomic.Int32
		client, _, _ := startIssue585MCPClient(t, MCPConfig{}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
			calls.Add(1)
			writeMCPJSONRPC(w, id, map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "ok"}}}}, nil)
		})
		if _, err := client.GetPrompt(ctx, "", nil); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("empty prompt name = %v", err)
		}
		if _, err := client.GetPrompt(ctx, "bad name", nil); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("bad prompt name = %v", err)
		}
		tooMany := make(map[string]string, maxMCPPromptArguments+1)
		for i := 0; i <= maxMCPPromptArguments; i++ {
			tooMany[fmt.Sprintf("a%d", i)] = "v"
		}
		if _, err := client.GetPrompt(ctx, "p", tooMany); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("too many args = %v", err)
		}
		if _, err := client.GetPrompt(ctx, "p", map[string]string{"bad name": "v"}); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("bad arg name = %v", err)
		}
		if _, err := client.GetPrompt(ctx, "p", map[string]string{"a": strings.Repeat("x", maxMCPPromptArgumentValueLen+1)}); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("long arg value = %v", err)
		}
		if _, err := client.GetPrompt(ctx, "p", map[string]string{"a": "bad\x00value"}); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("NUL arg value = %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("invalid GetPrompt arguments made %d server requests", calls.Load())
		}
	})

	t.Run("prompt list malformed and limits", func(t *testing.T) {
		var mode atomic.Int32
		var calls atomic.Int32
		client, _, _ := startIssue585MCPClient(t, MCPConfig{}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
			calls.Add(1)
			var result map[string]any
			switch mode.Load() {
			case 0:
				result = map[string]any{"prompts": "bad"}
			case 1:
				result = map[string]any{"prompts": []any{map[string]any{"name": ""}}}
			case 2:
				args := make([]any, maxMCPPromptArguments+1)
				for i := range args {
					args[i] = map[string]any{"name": fmt.Sprintf("a%d", i)}
				}
				result = map[string]any{"prompts": []any{map[string]any{"name": "p", "arguments": args}}}
			case 3:
				result = map[string]any{"prompts": []any{map[string]any{"name": "p", "arguments": []any{
					map[string]any{"name": "a"}, map[string]any{"name": "a"},
				}}}}
			case 4:
				result = map[string]any{"prompts": []any{map[string]any{"name": "p", "description": strings.Repeat("d", 4097)}}}
			case 5:
				result = map[string]any{"prompts": []any{}, "nextCursor": 123}
			case 6:
				result = map[string]any{"prompts": []any{
					map[string]any{"name": "a"}, map[string]any{"name": "b"}, map[string]any{"name": "c"},
				}}
			case 7:
				result = map[string]any{"prompts": []any{}, "nextCursor": "same"}
			case 8:
				cursor, _ := params["cursor"].(string)
				result = map[string]any{
					"prompts":    []any{map[string]any{"name": "p"}},
					"nextCursor": "c-" + cursor + "x",
				}
			}
			writeMCPJSONRPC(w, id, result, nil)
		})
		client.resourceLimits.maxPrompts = 2
		wantLimit := map[int32]bool{2: true, 4: true, 6: true}
		for i := int32(0); i <= 6; i++ {
			mode.Store(i)
			_, err := client.Prompts(ctx)
			if !errors.Is(err, ErrMCPProtocol) {
				t.Fatalf("prompts case %d error = %v, want protocol", i, err)
			}
			if wantLimit[i] != errors.Is(err, ErrMCPLimit) {
				t.Fatalf("prompts case %d limit=%v want %v (err=%v)", i, errors.Is(err, ErrMCPLimit), wantLimit[i], err)
			}
		}
		mode.Store(7)
		if _, err := client.Prompts(ctx); !errors.Is(err, ErrMCPProtocol) || !strings.Contains(err.Error(), "cursor loop") {
			t.Fatalf("prompts cursor loop error = %v", err)
		}
		mode.Store(8)
		calls.Store(0)
		client.resourceLimits.maxPromptPages = 2
		if _, err := client.Prompts(ctx); !errors.Is(err, ErrMCPProtocol) || !errors.Is(err, ErrMCPLimit) || !strings.Contains(err.Error(), "page count") {
			t.Fatalf("prompts page limit error = %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("prompts page requests = %d, want 2", calls.Load())
		}
	})

	t.Run("prompt get malformed limits redaction timeout", func(t *testing.T) {
		const secret = "ISSUE585-PROMPT-SECRET"
		var mode atomic.Int32
		var calls atomic.Int32
		entered := make(chan struct{}, 1)
		client, _, _ := startIssue585MCPClient(t, MCPConfig{
			Headers:        map[string]string{"Authorization": "Bearer " + secret},
			MaxPromptBytes: 16,
			MaxPromptLines: 3,
		}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
			if method != "prompts/get" {
				writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32601, "message": "unknown"})
				return
			}
			calls.Add(1)
			if mode.Load() == 20 {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return
			}
			textContent := func(text string) map[string]any {
				return map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": text}}}}
			}
			var result map[string]any
			var rpcErr any
			switch mode.Load() {
			case 0:
				result = map[string]any{"messages": []any{}}
			case 1:
				result = map[string]any{}
			case 2:
				result = map[string]any{"messages": []any{map[string]any{"role": "system", "content": map[string]any{"type": "text", "text": "x"}}}}
			case 3:
				result = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "", "text": "x"}}}}
			case 4:
				result = textContent("")
			case 5:
				result = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "x", "data": "eA=="}}}}
			case 6:
				result = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "image", "data": "%%%"}}}}
			case 7:
				result = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("i", 17)))}}}}
			case 8:
				result = textContent(strings.Repeat("t", 17))
			case 9:
				result = textContent("1\n2\n3\n4")
			case 10:
				result = map[string]any{"description": strings.Repeat("d", 4097), "messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "ok"}}}}
			case 11:
				rpcErr = map[string]any{"code": -32001, "message": "failed " + secret, "data": map[string]any{"auth": "Bearer " + secret}}
			case 12:
				result = textContent("ok")
			case 13:
				result = map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "image"}}}}
			}
			writeMCPJSONRPC(w, id, result, rpcErr)
		})
		for i := int32(0); i <= 10; i++ {
			mode.Store(i)
			_, err := client.GetPrompt(ctx, "p", nil)
			if !errors.Is(err, ErrMCPProtocol) {
				t.Fatalf("prompt get case %d error = %v, want protocol", i, err)
			}
			wantLimit := i == 7 || i == 8 || i == 9 || i == 10
			if wantLimit != errors.Is(err, ErrMCPLimit) {
				t.Fatalf("prompt get case %d limit=%v want %v (err=%v)", i, errors.Is(err, ErrMCPLimit), wantLimit, err)
			}
		}
		mode.Store(11)
		_, err := client.GetPrompt(ctx, "p", nil)
		var mcpErr *MCPError
		if !errors.As(err, &mcpErr) {
			t.Fatalf("prompt rpc error = %v, want *MCPError", err)
		}
		for _, text := range []string{err.Error(), mcpErr.Error(), string(mcpErr.Data)} {
			if strings.Contains(text, secret) || !strings.Contains(text, "[REDACTED]") {
				t.Fatalf("prompt error not redacted: %q", text)
			}
		}
		mode.Store(13)
		if _, err := client.GetPrompt(ctx, "p", nil); !errors.Is(err, ErrMCPProtocol) {
			t.Fatalf("non-text prompt without data error = %v, want ErrMCPProtocol", err)
		}
		mode.Store(12)
		if result, err := client.GetPrompt(ctx, "p", nil); err != nil || result.Messages[0].Content.Text != "ok" {
			t.Fatalf("GetPrompt ok = (%+v, %v)", result, err)
		}
		mode.Store(20)
		cancelCtx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := client.GetPrompt(cancelCtx, "hang", nil)
			done <- err
		}()
		waitMCP(t, entered, "prompts/get server entered")
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled GetPrompt error = %v, want ErrMCPTimeout+context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("GetPrompt did not return after cancellation (deadlock guard)")
		}
		_ = calls.Load()
	})
}

func TestMCPConfigResourcePromptContentLimits585(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  MCPConfig
	}{
		{"negative resource bytes", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxResourceBytes: -1}},
		{"resource bytes too high", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxResourceBytes: maxMCPContentBytesLimit + 1}},
		{"resource lines negative", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxResourceLines: -1}},
		{"resource lines too high", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxResourceLines: maxMCPContentLinesLimit + 1}},
		{"prompt bytes negative", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxPromptBytes: -1}},
		{"prompt bytes too high", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxPromptBytes: maxMCPContentBytesLimit + 1}},
		{"prompt lines negative", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxPromptLines: -1}},
		{"prompt lines too high", MCPConfig{Name: "srv", URL: "https://example.com/mcp", MaxPromptLines: maxMCPContentLinesLimit + 1}},
	} {
		if _, err := NewMCPClient(tc.cfg); err == nil {
			t.Fatalf("%s: NewMCPClient accepted invalid limits", tc.name)
		}
	}
	client, err := NewMCPClient(MCPConfig{
		Name: "srv", URL: "https://example.com/mcp",
		MaxResourceBytes: 128, MaxResourceLines: 4, MaxPromptBytes: 256, MaxPromptLines: 5,
	})
	if err != nil {
		t.Fatalf("NewMCPClient valid limits: %v", err)
	}
	if client.resourceLimits.maxResourceBytes != 128 || client.resourceLimits.maxResourceLines != 4 ||
		client.resourceLimits.maxPromptBytes != 256 || client.resourceLimits.maxPromptLines != 5 {
		t.Fatalf("client limits not applied: %+v", client.resourceLimits)
	}
	if err := ValidateMCPResourceURI("docs://ok/{not-template}"); err != nil {
		t.Fatalf("ValidateMCPResourceURI valid custom scheme: %v", err)
	}
	for _, raw := range []string{"", "docs://a b", "data:text/plain,x", "javascript:alert(1)", "docs://user:pass@host/x"} {
		if err := ValidateMCPResourceURI(raw); err == nil {
			t.Fatalf("ValidateMCPResourceURI(%q) accepted invalid URI", raw)
		}
	}
	for _, tmpl := range []string{"", "docs://{id", "docs://{}", "data:{id}", "https://x/{a b}"} {
		if err := ValidateMCPResourceTemplate(tmpl); err == nil {
			t.Fatalf("ValidateMCPResourceTemplate(%q) accepted invalid template", tmpl)
		}
	}
}

func TestMCPClientResourcesPromptsNotificationsAndReconnect585(t *testing.T) {
	leaktest.Check(t)
	var initCount atomic.Int32
	var expireNext atomic.Bool
	watchReady := make(chan struct{}, 8)
	watchEnded := make(chan struct{}, 8)
	triggerNotify := make(chan string, 8)
	disconnectWatch := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.Header.Get("Mcp-Session-Id") == "" || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				http.Error(w, "missing session/accept", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			watchReady <- struct{}{}
			for {
				select {
				case method := <-triggerNotify:
					writeMCPTestSSE(w, "message", fmt.Sprintf(`{"jsonrpc":"2.0","method":%q}`, method))
				case <-disconnectWatch:
					watchEnded <- struct{}{}
					return
				case <-r.Context().Done():
					watchEnded <- struct{}{}
					return
				}
			}
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := jsonx.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sess-%d", n))
			writeMCPJSONRPC(w, req.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"resources": map[string]any{}, "prompts": map[string]any{}, "tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "watch", "version": "1"},
			}, nil)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "resources/list":
			if expireNext.Swap(false) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, "session expired")
				return
			}
			writeMCPJSONRPC(w, req.ID, map[string]any{"resources": []any{map[string]any{"uri": "docs://a", "name": "a"}}}, nil)
		case "prompts/list":
			writeMCPJSONRPC(w, req.ID, map[string]any{"prompts": []any{map[string]any{"name": "summarize"}}}, nil)
		case "tools/list":
			writeMCPJSONRPC(w, req.ID, map[string]any{"tools": []any{}}, nil)
		default:
			writeMCPJSONRPC(w, req.ID, nil, map[string]any{"code": -32601, "message": "no"})
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewMCPClient(MCPConfig{
		Name: "watch", URL: server.URL, Timeout: 2 * time.Second,
		Reconnect: MCPReconnectConfig{
			Enabled: true, MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 25 * time.Millisecond,
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	})
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	resourcesChanged := make(chan struct{}, 8)
	promptsChanged := make(chan struct{}, 8)
	reconnected := make(chan struct{}, 8)
	// 仅设置资源/提示词回调也必须开启 Streamable HTTP 通知监听。
	client.SetResourcesChangedHandler(func() { resourcesChanged <- struct{}{} })
	client.SetPromptsChangedHandler(func() { promptsChanged <- struct{}{} })
	client.SetReconnectHandler(func() { reconnected <- struct{}{} })
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	waitMCP(t, watchReady, "watch stream with resources/prompts handlers only")

	triggerNotify <- "notifications/resources/list_changed"
	waitMCP(t, resourcesChanged, "resources/list_changed callback")
	triggerNotify <- "notifications/prompts/list_changed"
	waitMCP(t, promptsChanged, "prompts/list_changed callback")
	// 重复通知幂等回调（上层负责合并刷新）。
	for range 2 {
		triggerNotify <- "notifications/prompts/list_changed"
		waitMCP(t, promptsChanged, "duplicate prompts/list_changed callback")
	}
	for len(promptsChanged) > 0 {
		<-promptsChanged
	}

	// watch 断开触发重连并重新握手/重新打开 SSE 流。
	disconnectWatch <- struct{}{}
	waitMCP(t, watchEnded, "watch disconnected")
	waitMCP(t, reconnected, "reconnect after watch close")
	waitMCP(t, watchReady, "new watch after reconnect")
	if got := initCount.Load(); got != 2 || client.SessionID() != "sess-2" {
		t.Fatalf("reconnect state initCount=%d session=%q", got, client.SessionID())
	}

	// resources/list 返回 404 会触发会话失效重连后重试。
	expireNext.Store(true)
	resources, err := client.Resources(context.Background())
	if err != nil || len(resources) != 1 || resources[0].URI != "docs://a" {
		t.Fatalf("Resources after session expiry = (%+v, %v)", resources, err)
	}
	waitMCP(t, reconnected, "reconnect callback after 404 retry")
	if got := initCount.Load(); got != 3 || client.SessionID() != "sess-3" {
		t.Fatalf("after 404 initCount=%d session=%q", got, client.SessionID())
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-watchEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("watch stream did not end on Close (deadlock guard)")
	}
}

func TestMCPClientResourcesPromptsConcurrentCancelAndClose585(t *testing.T) {
	leaktest.Check(t)
	ctx := context.Background()
	hangEntered := make(chan struct{}, 4)
	client, _, _ := startIssue585MCPClient(t, MCPConfig{Timeout: 5 * time.Second}, func(w http.ResponseWriter, r *http.Request, id int64, method string, params map[string]any) {
		switch method {
		case "resources/list":
			writeMCPJSONRPC(w, id, map[string]any{"resources": []any{map[string]any{"uri": "docs://ok", "name": "ok"}}}, nil)
		case "resources/templates/list":
			writeMCPJSONRPC(w, id, map[string]any{"resourceTemplates": []any{map[string]any{"uriTemplate": "docs://{id}", "name": "t"}}}, nil)
		case "resources/read":
			uri, _ := params["uri"].(string)
			if uri == "docs://hang" {
				hangEntered <- struct{}{}
				<-r.Context().Done()
				return
			}
			writeMCPJSONRPC(w, id, map[string]any{"contents": []any{map[string]any{"uri": uri, "text": "ok"}}}, nil)
		case "prompts/list":
			writeMCPJSONRPC(w, id, map[string]any{"prompts": []any{map[string]any{"name": "p"}}}, nil)
		case "prompts/get":
			writeMCPJSONRPC(w, id, map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "ok"}}}}, nil)
		default:
			writeMCPJSONRPC(w, id, nil, map[string]any{"code": -32601, "message": "no"})
		}
	})

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*5)
	for i := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := range 5 {
				if _, err := client.Resources(ctx); err != nil {
					errs <- fmt.Errorf("worker %d/%d Resources: %w", worker, j, err)
					return
				}
				if _, err := client.ResourceTemplates(ctx); err != nil {
					errs <- fmt.Errorf("worker %d/%d ResourceTemplates: %w", worker, j, err)
					return
				}
				if _, err := client.ReadResource(ctx, "docs://ok"); err != nil {
					errs <- fmt.Errorf("worker %d/%d ReadResource: %w", worker, j, err)
					return
				}
				if _, err := client.Prompts(ctx); err != nil {
					errs <- fmt.Errorf("worker %d/%d Prompts: %w", worker, j, err)
					return
				}
				if _, err := client.GetPrompt(ctx, "p", nil); err != nil {
					errs <- fmt.Errorf("worker %d/%d GetPrompt: %w", worker, j, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.ReadResource(cancelCtx, "docs://hang")
		done <- err
	}()
	waitMCP(t, hangEntered, "blocked resources/read entered")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrMCPTimeout) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ReadResource error = %v, want ErrMCPTimeout+context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadResource did not return after cancellation (deadlock guard)")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
	if _, err := client.Resources(ctx); !errors.Is(err, ErrMCPClosed) {
		t.Fatalf("Resources after Close = %v, want ErrMCPClosed", err)
	}
}

func TestMCPStdioResourcesAndPromptsContract585(t *testing.T) {
	leaktest.Check(t)
	cfg := stdioHelperConfig(t, map[string]string{"MCP_HELPER_RESOURCES": "1"}, nil)
	cfg.MaxResourceBytes = 4096
	cfg.MaxResourceLines = 100
	cfg.MaxPromptBytes = 4096
	cfg.MaxPromptLines = 100
	client, err := NewMCPClient(cfg)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	ctx := context.Background()
	resources, err := client.Resources(ctx)
	if err != nil || len(resources) != 1 || resources[0].URI != "docs://helper/readme" {
		t.Fatalf("stdio Resources = (%+v, %v)", resources, err)
	}
	templates, err := client.ResourceTemplates(ctx)
	if err != nil || len(templates) != 1 || templates[0].URITemplate != "docs://helper/{id}" {
		t.Fatalf("stdio ResourceTemplates = (%+v, %v)", templates, err)
	}
	read, err := client.ReadResource(ctx, "docs://helper/readme")
	if err != nil || len(read.Contents) != 1 || !strings.Contains(read.Contents[0].Text, "stdio-resource") {
		t.Fatalf("stdio ReadResource = (%+v, %v)", read, err)
	}
	prompts, err := client.Prompts(ctx)
	if err != nil || len(prompts) != 1 || prompts[0].Name != "summarize" {
		t.Fatalf("stdio Prompts = (%+v, %v)", prompts, err)
	}
	result, err := client.GetPrompt(ctx, "summarize", map[string]string{"topic": "stdio"})
	if err != nil || len(result.Messages) != 1 || result.Messages[0].Content.Text != "prompt:stdio" {
		t.Fatalf("stdio GetPrompt = (%+v, %v)", result, err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
