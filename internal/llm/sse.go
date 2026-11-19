package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"eicode/internal/logx"
)

// idleTimeout 两次 SSE 事件之间的最大间隔,超时取消请求。
const idleTimeout = 60 * time.Second

// HTTP 一次流式 POST 的描述;三个适配器共用,负责开发日志与空闲看门狗。
type HTTP struct {
	Client  *http.Client
	Method  string
	URL     string
	Headers map[string]string
	Body    any
}

// DoSSE 执行请求并对每个 SSE 事件回调 onEvent(event, data)。
// 请求建立失败返回 error;流中协议错误由调用方在回调里自行转为 EventError。
func (h HTTP) DoSSE(ctx context.Context, onEvent func(event, data string)) error {
	client := h.Client
	if client == nil {
		client = &http.Client{}
	}
	method := h.Method
	if method == "" {
		method = http.MethodPost
	}

	body, err := json.Marshal(h.Body)
	if err != nil {
		return fmt.Errorf("构造请求体失败: %w", err)
	}
	logx.Dev().Info("http", "method", method, "url", h.URL, "body_bytes", len(body))
	logx.Dev().Debug("http request body", "json", redact(body))

	req, err := http.NewRequestWithContext(ctx, method, h.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range h.Headers {
		req.Header.Set(k, v)
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()
	logx.Dev().Info("http response", "status", resp.StatusCode, "ms", time.Since(start).Milliseconds())

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		logx.Dev().Debug("http error body", "body", string(b))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(b), 512))
	}

	return scanSSE(ctx, resp.Body, onEvent)
}

// scanSSE 逐事件解析 SSE 流。event 为 "event:" 字段(可空),
// data 为多行 "data:" 聚合结果。60s 无事件则取消 ctx 派生的内部 ctx。
func scanSSE(ctx context.Context, r io.Reader, onEvent func(event, data string)) error {
	innerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var last atomic.Int64
	last.Store(time.Now().Unix())
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-ctx.Done():
				return
			case <-innerCtx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(last.Load(), 0)) > idleTimeout {
					cancel()
					return
				}
			}
		}
	}()

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20) // 单行最大 4MB,容长 delta

	var event string
	var dataLines []string

	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		data := strings.Join(dataLines, "\n")
		logx.Dev().Debug("sse", "event", event, "data", truncate(data, 2048))
		last.Store(time.Now().Unix())
		onEvent(event, data)
		event, dataLines = "", nil
	}

	for sc.Scan() {
		line := sc.Text()
		line = strings.TrimRight(line, "\r")
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
			// 注释/心跳行,忽略
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush() // 流末尾未跟空行的容错

	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if innerCtx.Err() != nil {
			return fmt.Errorf("空闲超时(%v): %w", idleTimeout, innerCtx.Err())
		}
		return fmt.Errorf("读取 SSE 流失败: %w", err)
	}
	return nil
}

// redact 隐藏请求体里的敏感字段(api key 不在请求体,这里兜底脱敏常见命名)。
func redact(b []byte) string {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return truncate(string(b), 2048)
	}
	for k := range m {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "key") || strings.Contains(lk, "token") || strings.Contains(lk, "secret") {
			m[k] = "[REDACTED]"
		}
	}
	out, _ := json.Marshal(m)
	return truncate(string(out), 2048)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
