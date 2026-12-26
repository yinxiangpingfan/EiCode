// stop_test.go 结束信号归一化、System 传递与取消部分交付测试。
package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"eicode/internal/llm"
)

func TestStopReasonNormalization(t *testing.T) {
	cases := map[string]llm.StopKind{
		"end_turn":       llm.StopEndTurn,
		"stop_sequence":  llm.StopEndTurn,
		"pause_turn":     llm.StopEndTurn,
		"refusal":        llm.StopEndTurn,
		"tool_use":       llm.StopToolUse,
		"max_tokens":     llm.StopTruncated,
		"anything_else_": llm.StopUnspecified,
	}
	for reason, want := range cases {
		srv := sseServer(t, func(r *http.Request) (int, string) {
			return 200, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"" + reason + "\"},\"usage\":{\"output_tokens\":3}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
		})
		evs := collect(mustStream(t, srv))
		if len(evs) == 0 || evs[len(evs)-1].Kind != llm.EventDone {
			t.Fatalf("%s: 应 Done 结束: %+v", reason, evs)
		}
		if got := evs[len(evs)-1].Stop; got != want {
			t.Fatalf("%s: 期望 %v 得到 %v", reason, want, got)
		}
		if got := evs[len(evs)-1].StopReason; got != reason {
			t.Fatalf("%s: StopReason 期望 %q 得到 %q", reason, reason, got)
		}
	}
}

func TestMaxTokensOverride(t *testing.T) {
	var gotBody map[string]any
	srv := sseServer(t, func(r *http.Request) (int, string) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		return 200, "data: {\"type\":\"message_stop\"}\n\n"
	})
	c := cfg(srv.URL)
	c.MaxOutputTokens = 32000
	ch, err := New(c).Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if gotBody["max_tokens"] != float64(32000) {
		t.Fatalf("应使用配置的 max_output_tokens=32000: %v", gotBody["max_tokens"])
	}
}

func TestSystemFieldPassedNatively(t *testing.T) {
	var gotBody map[string]any
	srv := sseServer(t, func(r *http.Request) (int, string) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		return 200, "data: {\"type\":\"message_stop\"}\n\n"
	})
	p := New(cfg(srv.URL))
	ch, err := p.Stream(context.Background(), llm.Request{
		History: history(),
		System:  "You are EiCode in plan mode.",
	})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if got, _ := gotBody["system"].(string); got != "You are EiCode in plan mode." {
		t.Fatalf("system 字段: %v", gotBody["system"])
	}
}

// TestCancelDeliversPartial 取消时尽力交付已聚合的部分消息。
func TestCancelDeliversPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"半段\"}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // 挂住流直到客户端取消
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := New(cfg(srv.URL)).Stream(ctx, llm.Request{History: history()})
	if err != nil {
		t.Fatal(err)
	}
	var evs []llm.Event
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range ch {
			evs = append(evs, ev)
		}
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done

	var last llm.Event
	for _, ev := range evs {
		last = ev
	}
	if last.Kind != llm.EventDone || !last.Partial {
		t.Fatalf("应交付部分消息: %+v", last)
	}
	if last.Message == nil || last.Message.Text() != "半段" {
		t.Fatalf("部分消息内容: %+v", last.Message)
	}
	if last.Stop != llm.StopUnspecified {
		t.Fatalf("部分交付不带结束信号: %v", last.Stop)
	}
}

func mustStream(t *testing.T, srv *httptest.Server) <-chan llm.Event {
	t.Helper()
	ch, err := New(cfg(srv.URL)).Stream(context.Background(), llm.Request{History: history()})
	if err != nil {
		t.Fatal(err)
	}
	return ch
}
