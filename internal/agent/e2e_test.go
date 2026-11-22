package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"eicode/internal/config"
	"eicode/internal/llm"
	"eicode/internal/llm/anthropic"
	"eicode/internal/tool"
)

// TestE2EAnthropicToolLoop 真 anthropic 适配器 + 真 agent 循环 + 真工具:
// 第一轮流式返回 thinking(带签名)+ tool_use(read);
// 断言第二轮请求体含 tool_result 与原样回传的签名思考块。
func TestE2EAnthropicToolLoop(t *testing.T) {
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "note.txt"), []byte("hello eicode\n"), 0o644)

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		n := len(bodies)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		var payload string
		if n == 1 {
			payload = strings.Join([]string{
				`data: {"type":"message_start","message":{"usage":{"input_tokens":5}}}`,
				``,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`,
				``,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"需要读文件"}}`,
				``,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG-1"}}`,
				``,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_e2e","name":"read"}}`,
				``,
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"note.txt\"}"}}`,
				``,
				`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`,
				``,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n")
		} else {
			payload = strings.Join([]string{
				`data: {"type":"message_start","message":{"usage":{"input_tokens":25}}}`,
				``,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"文件内容是 hello eicode"}}`,
				``,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}`,
				``,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n")
		}
		io.WriteString(w, payload)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()

	cfg := &config.Config{
		Provider: config.ProviderAnthropic, Model: "claude-sonnet-4",
		BaseURL: srv.URL, APIKey: "sk-test",
		Thinking: config.Thinking{Enabled: true, BudgetTokens: 4096},
	}
	tools, _ := tool.Builtin(cwd)
	a := New(anthropic.New(cfg), tools, nil)

	evs := collectEvents(t, a.Run(context.Background(), []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: "读 note.txt 告诉我内容"}}},
	}, RunOpts{}))
	_ = evs

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("应两次请求: %d", len(bodies))
	}
	var second map[string]any
	json.Unmarshal([]byte(bodies[1]), &second)
	msgs := second["messages"].([]any)
	b, _ := json.Marshal(msgs)
	// 第二轮历史:user、assistant(thinking+sig+tool_use)、user(tool_result)
	if !strings.Contains(string(b), `"tool_result"`) || !strings.Contains(string(b), "toolu_e2e") {
		t.Fatalf("第二轮缺 tool_result: %s", b)
	}
	if !strings.Contains(string(b), "SIG-1") || !strings.Contains(string(b), `"thinking"`) {
		t.Fatalf("第二轮缺签名思考块回传: %s", b)
	}
	if !strings.Contains(string(b), "hello eicode") {
		t.Fatalf("工具结果应进历史: %s", b)
	}
	// TurnDone 到达且最终文本正确
	last := evs[len(evs)-1]
	if last.Kind != EventTurnDone || last.End != EndDone || last.Message.Text() != "文件内容是 hello eicode" {
		t.Fatalf("最终事件: %+v", last)
	}
	if last.Usage.InputTokens != 30 { // 5+25 累计
		t.Fatalf("usage 累计: %+v", last.Usage)
	}
}
