package mcp

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"eicode/internal/logx"
)

// transportFactory 按声明创建传输层与可选的兜底清理函数(会话关闭后调用,可为 nil)。
type transportFactory func(m *Manager, spec Spec, oauth sdkauth.OAuthHandler) (sdkmcp.Transport, io.Closer, error)

// defaultTransport 按 type 装配 SDK 的传输层。
func defaultTransport(m *Manager, spec Spec, oauth sdkauth.OAuthHandler) (sdkmcp.Transport, io.Closer, error) {
	if spec.Type == "stdio" {
		return m.stdioTransport(spec)
	}
	return &sdkmcp.StreamableClientTransport{
		Endpoint:   spec.URL,
		HTTPClient: m.httpClient(spec.Headers),
		// MaxRetries 保持 SDK 缺省(断流后的重连重试)。
		OAuthHandler: oauth, // nil = 不走 OAuth
	}, nil, nil
}

// stdioTransport 子进程:继承 eicode 的全部环境变量,env 项覆盖;
// stderr 进开发日志(server 可用它写日志);关闭时先关 stdin,2s 后 SIGTERM,再 SIGKILL(由 SDK 完成)。
func (m *Manager) stdioTransport(spec Spec) (sdkmcp.Transport, io.Closer, error) {
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Env = mergeEnv(spec.Env)
	if m.opts.Cwd != "" {
		cmd.Dir = m.opts.Cwd
	}
	cmd.Stderr = &lineWriter{sink: func(line string) {
		logx.Dev().Debug("MCP server stderr", "server", spec.Name, "line", line)
	}}
	return &sdkmcp.CommandTransport{Command: cmd, TerminateDuration: 2 * time.Second}, nil, nil
}

// httpClient 带静态请求头的 HTTP 客户端(SDK 的传输层没有请求头字段,经 RoundTripper 注入)。
func (m *Manager) httpClient(headers map[string]string) *http.Client {
	base := http.DefaultTransport
	if m.opts.BaseTransport != nil {
		base = m.opts.BaseTransport
	}
	return &http.Client{Transport: &headerTransport{base: base, headers: headers}}
}

type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	return h.base.RoundTrip(clone)
}

// mergeEnv 当前环境 + 覆盖项,去重后按名排序(exec 对重复键的处理因平台而异)。
func mergeEnv(overrides map[string]string) []string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	for k, v := range overrides {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// lineWriter 按行交给 sink 的 io.Writer(超长行截断)。
type lineWriter struct {
	sink func(string)
	buf  []byte
}

const maxLogLine = 4 << 10

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			if len(w.buf) > maxLogLine { // 没有换行的超长输出:截断落地,避免无限缓存
				w.emit(w.buf[:maxLogLine])
				w.buf = w.buf[:0]
			}
			break
		}
		w.emit(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

func (w *lineWriter) emit(b []byte) {
	if len(bytes.TrimSpace(b)) > 0 {
		w.sink(string(b))
	}
}
