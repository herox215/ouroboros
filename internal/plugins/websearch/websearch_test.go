package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"ouroboros/internal/kernel"
	"ouroboros/plugin"
)

// withoutEngines makes the fallback find nothing at once: a test about the
// search of Exa asks no search engine, and none of these tests reaches the
// network.
func withoutEngines(t *testing.T) {
	t.Helper()
	old := engines
	engines = []engine{answering("test", nil, errors.New("no engine is asked in a test"))}
	t.Cleanup(func() { engines = old })
}

// mcp is a server that speaks the MCP of the SDK: it greets the session, and
// answers the tool web_search_exa with what call writes.
func mcp(t *testing.T, call func(w http.ResponseWriter, id, args json.RawMessage)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed) // ouro listens to no stream of the server
			return
		}
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Errorf("request: %s", r.Method)
			return
		}
		if len(request.ID) == 0 { // a notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if request.Method != "tools/call" {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"exa","version":"1"}}}`, request.ID)
			return
		}
		if request.Params.Name != "web_search_exa" {
			t.Errorf("tool %q", request.Params.Name)
		}
		call(w, request.ID, request.Params.Arguments)
	}))
}

// reply is a result of the tool of Exa, as the server answers with it.
func reply(w http.ResponseWriter, id json.RawMessage, result string) {
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result)
}

func TestStaticDocumentationGuidance(t *testing.T) {
	description := (&search{}).tool().Description
	for _, want := range []string{
		"Verify important claims against source content",
		"use an available HTTP mechanism first for static documentation",
		"browser only when JavaScript or interaction is needed",
	} {
		if !strings.Contains(description, want) {
			t.Errorf("description lacks %q", want)
		}
	}
	if strings.Contains(description, "Use browser to open sources") {
		t.Fatal("description still directs static sources to the browser")
	}
}

func TestSearch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "sse"}[stream], func(t *testing.T) {
			server := mcp(t, func(w http.ResponseWriter, id, args json.RawMessage) {
				var a struct {
					Query                string `json:"query"`
					NumResults           int    `json:"numResults"`
					ContextMaxCharacters int    `json:"contextMaxCharacters"`
				}
				if err := json.Unmarshal(args, &a); err != nil {
					t.Error(err)
				}
				if a.Query != "ouro" || a.NumResults != 5 || a.ContextMaxCharacters != 10000 {
					t.Errorf("arguments: %+v", a)
				}
				payload := `{"content":[{"type":"text","text":"Title: Ouro\nURL: https://example.com"},{"type":"text","text":"more"}]}`
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: message\ndata: "+`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\r\n\r\n", id, payload)
					return
				}
				reply(w, id, payload)
			})
			defer server.Close()
			s := &search{client: server.Client(), endpoint: server.URL}
			out, err := s.tool().Run(context.Background(), json.RawMessage(`{"query":" ouro "}`))
			if err != nil || !strings.Contains(out, "https://example.com") || !strings.HasSuffix(out, "more") {
				t.Fatalf("%q, %v", out, err)
			}
		})
	}
}

func TestSearchFailures(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		status                  int
		body, contentType, want string
	}{
		{"quota", 429, "", "", "Retry-After: 60"},
		{"unavailable", 503, "", "", "HTTP 503"},
		{"invalid", 200, "not json", "application/json", "failed to decode response"},
		{"rpc error", 200, `{"error":{"code":-32000,"message":"quota reached"}}`, "application/json", "failed to decode response"},
		{"tool error", 200, `{"result":{"isError":true,"content":[{"type":"text","text":"failed"}]}}`, "application/json", "failed to decode response"},
		{"missing", 200, `{}`, "application/json", "failed to decode response"},
		// What a server accepts, as it does the greeting of the session, is
		// no failure of the search: the answer that is none is.
		{"accepted", 202, "", "application/json", "failed to decode response"},
		{"empty stream", 200, ": ping\n\n", "text/event-stream", "terminated without response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withoutEngines(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()
			s := &search{client: server.Client(), endpoint: server.URL}
			_, err := s.run(context.Background(), args{Query: "ouro"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s, got %v", tc.want, err)
			}
		})
	}
}

// An answer of Exa over 1 MiB fails the search with what it was: the SDK
// holds a whole response in memory, so the bound is kept as it is read.
func TestSearchResponseBound(t *testing.T) {
	forbidFallback(t)
	server := mcp(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"`, id)
		w.Write(bytes.Repeat([]byte("x"), maxResponse))
		w.Write([]byte(`"}]}}`))
	})
	defer server.Close()
	s := &search{client: server.Client(), endpoint: server.URL, private: true}
	_, err := s.run(context.Background(), args{Query: "ouro"})
	if err == nil || !strings.Contains(err.Error(), "the search of Exa returned more than 1 MiB") {
		t.Fatalf("an answer over the bound: %v", err)
	}
}

func TestSearchArgumentsAndCancellation(t *testing.T) {
	withoutEngines(t)
	s := &search{client: http.DefaultClient, endpoint: "http://127.0.0.1:1"}
	for _, raw := range []string{
		`{"query":" "}`, `{"query":"ouro","limit":-1}`, `{"query":"ouro","limit":11}`,
		`{"query":"ouro","unknown":true}`, `{"query":true}`,
	} {
		if _, err := s.tool().Run(context.Background(), json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	if _, err := s.run(context.Background(), args{Query: strings.Repeat("x", 4097)}); err == nil {
		t.Error("accepted long query")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.run(ctx, args{Query: "ouro"}); err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("%v", err)
	}
}

func TestResultAndView(t *testing.T) {
	text := bounded(strings.Repeat("ä", maxOutput))
	if len(text) > maxOutput || !utf8.ValidString(text) || !strings.Contains(text, "truncated") {
		t.Fatal("invalid truncation")
	}
	if Show(json.RawMessage(`{"query":"ouro"}`)) != "searching the web for ouro" || Show(json.RawMessage("bad")) != "" {
		t.Fatal("invalid tool view")
	}
}

// roundTrip is a transport of these tests: it answers every request itself,
// and none reaches the network.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// breaking is a client whose answers are 200 and break off while their body
// is read, as a connection that is reset does.
func breaking() *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body := io.NopCloser(iotest.ErrReader(errors.New("connection reset")))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: r}, nil
	})}
}

// The plugin contributes the tool with its view, and the tool searches where
// its settings say.
func TestPlugin(t *testing.T) {
	var ctx *plugin.Context
	k := kernel.New()
	if err := k.Start(Plugin(), plugin.New("spy", func(c *plugin.Context, _ struct{}) error { ctx = c; return nil })); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	tools, views := plugin.All[plugin.Tool](ctx), plugin.All[plugin.ToolView](ctx)
	if len(tools) != 1 || tools[0].Name != Tool || tools[0].Configure == nil || len(views) != 1 || views[0].Tool != Tool || views[0].Detail == nil {
		t.Fatalf("tools %+v, views %+v", tools, views)
	}
	if got := views[0].Show(json.RawMessage(`{"query":"ouro"}`)); got != "searching the web for ouro" {
		t.Fatalf("view: %q", got)
	}
	forbidFallback(t)
	server := mcp(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
		reply(w, id, `{"content":[{"type":"text","text":"Title: Ouro"}]}`)
	})
	defer server.Close()
	cfg, _ := json.Marshal(settings{Endpoint: server.URL})
	configured, err := tools[0].Configure(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := configured.Run(context.Background(), json.RawMessage(`{"query":"ouro"}`)); err != nil || out != "Title: Ouro" {
		t.Fatalf("%q, %v", out, err)
	}
}

// What breaks before the answer of Exa is read is an error, and an explicit
// endpoint does not fall back on it.
func TestExaRequestFailures(t *testing.T) {
	forbidFallback(t)
	s := &search{client: http.DefaultClient, endpoint: "http://[::1", private: true}
	if _, err := s.run(context.Background(), args{Query: "ouro"}); err == nil || !strings.Contains(err.Error(), "the search of Exa") {
		t.Fatalf("an endpoint that is no URL: %v", err)
	}
	s = &search{client: breaking(), endpoint: "http://exa.test/mcp", private: true}
	if _, err := s.run(context.Background(), args{Query: "ouro"}); err == nil || !strings.Contains(err.Error(), "the search of Exa") {
		t.Fatalf("an answer that breaks off: %v", err)
	}
}

// A query of up to 4096 bytes and a limit of 1 to 10 are taken as they are;
// others are refused with what is wrong, and never sent.
func TestSearchArgumentBounds(t *testing.T) {
	forbidFallback(t)
	var asked []string
	server := mcp(t, func(w http.ResponseWriter, id, args json.RawMessage) {
		var a struct {
			Query      string
			NumResults int
		}
		json.Unmarshal(args, &a)
		asked = append(asked, fmt.Sprintf("%d %d", len(a.Query), a.NumResults))
		reply(w, id, `{"content":[{"type":"text","text":"found"}]}`)
	})
	defer server.Close()
	s := &search{client: server.Client(), endpoint: server.URL, private: true}
	for _, tc := range []struct {
		a    args
		want string
	}{
		{args{Query: strings.Repeat("x", 4096), Limit: 1}, ""},
		{args{Query: "ouro", Limit: 10}, ""},
		{args{Query: "ouro"}, ""},
		{args{Query: strings.Repeat("x", 4097)}, "the search query is longer than 4096 bytes"},
		{args{Query: "ouro", Limit: -1}, "limit must be between 1 and 10"},
		{args{Query: "ouro", Limit: 11}, "limit must be between 1 and 10"},
		{args{Query: " \t"}, "web_search needs a query"},
	} {
		out, err := s.run(context.Background(), tc.a)
		if tc.want == "" && (err != nil || out != "found") || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%.20q, limit %d: %q, %v", tc.a.Query, tc.a.Limit, out, err)
		}
	}
	if strings.Join(asked, ",") != "4096 1,4 10,4 5" {
		t.Fatalf("asked %v", asked)
	}
}

type zeroReader struct{}

func (zeroReader) Read([]byte) (int, error) { return 0, nil }

func TestExaToolErrorEmptyOutputAndLimitedReader(t *testing.T) {
	forbidFallback(t)

	errServer := mcp(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
		reply(w, id, `{"isError":true,"content":[{"type":"text","text":"quota exceeded"}]}`)
	})
	defer errServer.Close()
	s := &search{client: errServer.Client(), endpoint: errServer.URL, private: true}
	if _, err := s.run(context.Background(), args{Query: "ouro"}); err == nil || !strings.Contains(err.Error(), "the search of Exa failed: quota exceeded") {
		t.Fatalf("tool error = %v", err)
	}

	emptyServer := mcp(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
		reply(w, id, `{"content":[{"type":"text","text":"   "}]}`)
	})
	defer emptyServer.Close()
	s = &search{client: emptyServer.Client(), endpoint: emptyServer.URL, private: true}
	if out, err := s.run(context.Background(), args{Query: "ouro"}); err != nil || out != "no search results found" {
		t.Fatalf("empty output = %q, %v", out, err)
	}

	var buf [8]byte
	eofLim := &limited{ReadCloser: io.NopCloser(bytes.NewReader(nil)), read: maxResponse}
	if n, err := eofLim.Read(buf[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("limited EOF = %d, %v", n, err)
	}
	stallLim := &limited{ReadCloser: io.NopCloser(zeroReader{}), read: maxResponse}
	if n, err := stallLim.Read(buf[:]); n != 0 || !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("limited stall = %d, %v", n, err)
	}
}

func TestWebSearchToolIsConcurrent(t *testing.T) {
	s := &search{endpoint: endpoint}
	tool := s.tool()
	if !tool.Concurrent {
		t.Fatal("web_search tool should be Concurrent")
	}
	configured, err := tool.Configure(json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !configured.Concurrent {
		t.Fatal("configured web_search tool should preserve Concurrent")
	}
}
