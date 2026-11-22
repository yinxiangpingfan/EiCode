package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"eicode/internal/config"
	"eicode/internal/llm"
	"eicode/internal/llm/anthropic"
	"eicode/internal/llm/openaichat"
	"eicode/internal/llm/openairesponses"
	"eicode/internal/tool"
)

func TestIncompleteToolStreamNeverDispatches(t *testing.T) {
	cases := []struct {
		name     string
		provider func(*config.Config) llm.Provider
		sse      string
	}{
		{"anthropic", func(c *config.Config) llm.Provider { return anthropic.New(c) }, `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_test","name":"read"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"input.txt\"}"}}

`},
		{"chat", func(c *config.Config) llm.Provider { return openaichat.New(c) }, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_test","function":{"name":"read","arguments":"{\"path\":\"input.txt\"}"}}]},"finish_reason":null}]}

`},
		{"responses", func(c *config.Config) llm.Provider { return openairesponses.New(c) }, `data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_test","call_id":"call_test","name":"read"}}

data: {"type":"response.function_call_arguments.delta","item_id":"fc_test","delta":"{\"path\":\"input.txt\"}"}

`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) != 1 {
					http.Error(w, "unexpected continuation", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.sse)
			}))
			defer srv.Close()
			registry, err := tool.Builtin(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			provider := tc.provider(&config.Config{Model: "fixture", BaseURL: srv.URL, APIKey: "fixture"})
			events := collectEvents(t, New(provider, registry, nil).Run(context.Background(), userMsg("read"), RunOpts{}))
			last := events[len(events)-1]
			if len(events) != 2 || events[0].Kind != EventUser || last.Kind != EventTurnDone || last.End != EndProtocolError || len(last.History) != 1 || requests.Load() != 1 {
				t.Fatalf("incomplete stream should stop before tool dispatch, got %d events and %d requests; terminal event: %+v", len(events), requests.Load(), last)
			}
		})
	}
}
