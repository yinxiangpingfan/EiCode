package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---- 测试用的 MCP server 与传输层 ----

type echoArgs struct {
	Text string `json:"text" jsonschema:"text to echo"`
}

func echo(_ context.Context, _ *sdkmcp.CallToolRequest, args echoArgs) (*sdkmcp.CallToolResult, any, error) {
	return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "echo: " + args.Text}}}, nil, nil
}

func failTool(_ context.Context, _ *sdkmcp.CallToolRequest, _ map[string]any) (*sdkmcp.CallToolResult, any, error) {
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "coffee machine offline"}},
		IsError: true,
	}, nil, nil
}

// newTestServer 带 echo / fail 两个工具的 SDK server;readOnly 标注用于目录元数据断言。
func newTestServer(name, instructions string) *sdkmcp.Server {
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: name, Version: "0.1-test"},
		&sdkmcp.ServerOptions{Instructions: instructions})
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "echo", Description: "Echo text back",
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true, Title: "Echo"}}, echo)
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "fail", Description: "Always fails"}, failTool)
	return srv
}

// memFactory 内存传输:每个 server 背后一个 SDK server;记录连接次数,可模拟对端断开。
type memFactory struct {
	mu       sync.Mutex
	connects map[string]int
	sessions map[string]*sdkmcp.ServerSession
	fail     map[string]error
}

func newMemFactory() *memFactory {
	return &memFactory{connects: map[string]int{}, sessions: map[string]*sdkmcp.ServerSession{}, fail: map[string]error{}}
}

func (f *memFactory) transport(_ *Manager, spec Spec, _ sdkauth.OAuthHandler) (sdkmcp.Transport, io.Closer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connects[spec.Name]++
	if err, ok := f.fail[spec.Name]; ok {
		return nil, nil, err
	}
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	ss, err := newTestServer(spec.Name, "Instructions for "+spec.Name+"\nsecond line").Connect(context.Background(), serverTransport, nil)
	if err != nil {
		return nil, nil, err
	}
	f.sessions[spec.Name] = ss
	return clientTransport, nil, nil
}

func (f *memFactory) connectCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connects[name]
}

// drop 关闭对端会话,模拟子进程退出 / 会话失效。
func (f *memFactory) drop(name string) {
	f.mu.Lock()
	ss := f.sessions[name]
	f.mu.Unlock()
	if ss != nil {
		_ = ss.Close()
	}
}

func spec(name, typ string) Spec {
	return Spec{Name: name, Enabled: true, Type: typ, Command: "unused", URL: "http://unused.invalid/mcp",
		StartupTimeout: 5 * time.Second, Timeout: 5 * time.Second}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("等待条件超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func statusOf(m *Manager, name string) Status {
	for _, st := range m.Statuses() {
		if st.Name == name {
			return st
		}
	}
	return Status{Name: name, State: State(-1)}
}

// ---- Manager ----

func TestConnectCallAndCatalog(t *testing.T) {
	f := newMemFactory()
	m := New([]Spec{spec("alpha", "stdio"), spec("beta", "stdio"), {Name: "off", Type: "stdio"}},
		Options{Transport: f.transport, ClientVersion: "test"})
	m.Start()
	defer m.Close()
	m.WaitReady(context.Background(), 5*time.Second)

	for _, name := range []string{"alpha", "beta"} {
		if st := statusOf(m, name); st.State != StateReady || st.Tools != 2 || st.Exposure != "codemode" {
			t.Fatalf("%s 状态不符: %+v", name, st)
		}
	}
	if st := statusOf(m, "off"); st.State != StateDisabled {
		t.Fatalf("未启用的 server 应为已禁用: %+v", st)
	}

	servers := m.Servers()
	if len(servers) != 2 || servers[0].Name != "alpha" {
		t.Fatalf("目录应只含就绪的 server 且按名排序: %+v", servers)
	}
	info := servers[0]
	if info.Summary() != "Instructions for alpha" || info.ServerName != "alpha" || info.Version != "0.1-test" {
		t.Fatalf("server 信息不符: %+v", info)
	}
	echoTool, ok := info.Tool("echo")
	if !ok || !echoTool.ReadOnly || echoTool.Title != "Echo" {
		t.Fatalf("echo 的目录元数据不符: %+v", echoTool)
	}
	failT, _ := info.Tool("fail")
	if failT.ReadOnly || !failT.Destructive {
		t.Fatalf("fail 应为非只读、destructiveHint 缺省 true: %+v", failT)
	}
	if len(echoTool.InputSchema) == 0 || !strings.Contains(string(echoTool.InputSchema), `"text"`) {
		t.Fatalf("inputSchema 应保留原始 JSON: %s", echoTool.InputSchema)
	}

	res, err := m.Call(context.Background(), "alpha", "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || res.Text != "echo: hi" || res.IsError {
		t.Fatalf("调用 echo: %+v err=%v", res, err)
	}
	res, err = m.Call(context.Background(), "beta", "fail", nil)
	if err != nil || !res.IsError || res.Text != "coffee machine offline" {
		t.Fatalf("工具自报错误应作为 IsError 结果: %+v err=%v", res, err)
	}
	if _, err := m.Call(context.Background(), "nope", "echo", nil); !errors.Is(err, ErrUnknownServer) {
		t.Fatalf("未知 server: %v", err)
	}
	if _, err := m.Call(context.Background(), "off", "echo", nil); !errors.Is(err, ErrDisabled) {
		t.Fatalf("已禁用 server: %v", err)
	}
	if _, err := m.Call(context.Background(), "alpha", "missing", nil); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("不存在的工具应报错并带工具名: %v", err)
	}
}

func TestLazyReconnect(t *testing.T) {
	f := newMemFactory()
	m := New([]Spec{spec("alpha", "stdio")}, Options{Transport: f.transport})
	m.Start()
	defer m.Close()
	m.WaitReady(context.Background(), 5*time.Second)

	f.drop("alpha")
	waitFor(t, func() bool { return statusOf(m, "alpha").State == StateFailed })
	if st := statusOf(m, "alpha"); !strings.Contains(st.Err, "连接断开") {
		t.Fatalf("断开原因: %+v", st)
	}

	res, err := m.Call(context.Background(), "alpha", "echo", json.RawMessage(`{"text":"again"}`))
	if err != nil || res.Text != "echo: again" {
		t.Fatalf("惰性重连后应可调用: %+v err=%v", res, err)
	}
	if n := f.connectCount("alpha"); n != 2 {
		t.Fatalf("应恰好重连一次,实际连接 %d 次", n)
	}
	if st := statusOf(m, "alpha"); st.State != StateReady {
		t.Fatalf("重连后应恢复就绪: %+v", st)
	}
}

func TestConnectFailure(t *testing.T) {
	f := newMemFactory()
	f.fail["bad"] = errors.New("command not found")
	m := New([]Spec{spec("bad", "stdio")}, Options{Transport: f.transport})
	m.Start()
	defer m.Close()
	m.WaitReady(context.Background(), 5*time.Second)

	st := statusOf(m, "bad")
	if st.State != StateFailed || !strings.Contains(st.Err, "command not found") {
		t.Fatalf("启动失败应记录原因: %+v", st)
	}
	if _, err := m.Call(context.Background(), "bad", "echo", nil); err == nil {
		t.Fatal("失败的 server 调用应报错")
	}
	if n := f.connectCount("bad"); n != 2 {
		t.Fatalf("调用应触发一次重连尝试,实际连接 %d 次", n)
	}
}

// ---- stdio 子进程 ----

// TestStdioHelperProcess 不是测试:被 TestStdioEndToEnd 当作子进程拉起,充当 MCP server。
func TestStdioHelperProcess(t *testing.T) {
	if os.Getenv("EICODE_MCP_HELPER") != "1" {
		t.Skip("helper process")
	}
	type envArgs struct{}
	wd, _ := os.Getwd()
	report := func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: os.Getenv("EICODE_MCP_HELPER_NAME") + " @ " + wd}}}, nil, nil
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "helper", Version: "0"}, &sdkmcp.ServerOptions{Instructions: "stdio helper.\nsecond line"})
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "report"}, report)
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "echo", Description: "Echo"}, echo)
	if err := srv.Run(context.Background(), &sdkmcp.StdioTransport{}); err != nil {
		os.Exit(3)
	}
	os.Exit(0) // 不让 testing 框架往 stdout 写 PASS
}

func TestStdioEndToEnd(t *testing.T) {
	cwd := t.TempDir()
	s := Spec{Name: "helper", Enabled: true, Type: "stdio", Command: os.Args[0],
		Args: []string{"-test.run=^TestStdioHelperProcess$"}, Env: map[string]string{"EICODE_MCP_HELPER": "1", "EICODE_MCP_HELPER_NAME": "from-env"},
		Description: "  点咖啡的 helper\n第二行", StartupTimeout: 10 * time.Second, Timeout: 5 * time.Second}
	m := New([]Spec{s}, Options{Cwd: cwd, ClientVersion: "test"})
	m.Start()
	defer m.Close()
	m.WaitReady(context.Background(), 15*time.Second)

	st := statusOf(m, "helper")
	if st.State != StateReady || st.Tools != 2 {
		t.Fatalf("stdio server 未就绪: %+v", st)
	}
	res, err := m.Call(context.Background(), "helper", "report", nil)
	realCwd, _ := filepath.EvalSymlinks(cwd) // macOS 上 /var 是 /private/var 的符号链接
	if err != nil || (res.Text != "from-env @ "+cwd && res.Text != "from-env @ "+realCwd) {
		t.Fatalf("env 覆盖与工作目录未生效: %+v err=%v", res, err)
	}
	info := m.Servers()[0]
	if info.Summary() != "点咖啡的 helper" || info.Instructions != "stdio helper.\nsecond line" {
		t.Fatalf("简介应取配置 description 首行: %+v", info)
	}
	if _, err := m.Call(context.Background(), "helper", "echo", json.RawMessage(`{"text":"x"}`)); err != nil {
		t.Fatalf("第二次调用: %v", err)
	}
	m.Close()
	// Close 之后子进程应已退出:再连一次验证端口/进程没有残留问题
	m2 := New([]Spec{s}, Options{Cwd: cwd})
	m2.Start()
	m2.WaitReady(context.Background(), 15*time.Second)
	if st := statusOf(m2, "helper"); st.State != StateReady {
		t.Fatalf("重新启动应能再次连上: %+v", st)
	}
	m2.Close()
}

// ---- Streamable HTTP:旧版(有会话)与新版(无状态) ----

func TestStreamableHTTP(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stateless bool
	}{{"legacy", false}, {"stateless", true}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer("http", "http server instructions")
			ts := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv },
				&sdkmcp.StreamableHTTPOptions{Stateless: tc.stateless}))
			defer ts.Close()

			s := spec("web", "http")
			s.URL = ts.URL
			m := New([]Spec{s}, Options{ClientVersion: "test"})
			m.Start()
			defer m.Close()
			m.WaitReady(context.Background(), 10*time.Second)

			if st := statusOf(m, "web"); st.State != StateReady || st.Tools != 2 {
				t.Fatalf("http server 未就绪: %+v", st)
			}
			res, err := m.Call(context.Background(), "web", "echo", json.RawMessage(`{"text":"over http"}`))
			if err != nil || res.Text != "echo: over http" {
				t.Fatalf("http 调用: %+v err=%v", res, err)
			}
			// 静态请求头经 RoundTripper 注入:server 端校验 X-Eicode 头,缺失即 403
			var sawHeader atomic.Bool
			hdr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawHeader.Store(r.Header.Get("X-Eicode") == "yes")
				if !sawHeader.Load() {
					http.Error(w, "missing header", http.StatusForbidden)
					return
				}
				sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv },
					&sdkmcp.StreamableHTTPOptions{Stateless: true}).ServeHTTP(w, r)
			}))
			defer hdr.Close()
			s2 := spec("hdr", "http")
			s2.URL, s2.Headers = hdr.URL, map[string]string{"X-Eicode": "yes"}
			m2 := New([]Spec{s2}, Options{})
			m2.Start()
			defer m2.Close()
			m2.WaitReady(context.Background(), 10*time.Second)
			if st := statusOf(m2, "hdr"); st.State != StateReady || !sawHeader.Load() {
				t.Fatalf("带请求头的连接: %+v saw=%v", st, sawHeader.Load())
			}
		})
	}
}

// ---- OAuth 2.1 ----

// fakeAuthServer 一个最小的授权服务器:元数据、动态注册、授权码(+PKCE)、令牌与刷新。
type fakeAuthServer struct {
	t           *testing.T
	ts          *httptest.Server
	mu          sync.Mutex
	codes       map[string]fakeCode
	access      map[string]time.Time
	refresh     map[string]bool
	register    map[string]bool // 允许的 redirect_uri
	issued      atomic.Int32
	codesIssued atomic.Int32
	refreshed   atomic.Int32  // refresh_token 授权次数
	firstTTL    time.Duration // 第一个令牌很短,之后的很长
	first       atomic.Bool
}

type fakeCode struct {
	clientID, redirectURI, challenge string
}

func newFakeAuthServer(t *testing.T, ttl time.Duration) *fakeAuthServer {
	a := &fakeAuthServer{t: t, codes: map[string]fakeCode{}, access: map[string]time.Time{}, refresh: map[string]bool{}, register: map[string]bool{},
		firstTTL: ttl}
	a.first.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": a.ts.URL, "authorization_endpoint": a.ts.URL + "/authorize", "token_endpoint": a.ts.URL + "/token",
			"registration_endpoint": a.ts.URL + "/register", "response_types_supported": []string{"code"},
			"grant_types_supported":            []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"},
			"scopes_supported": []string{"mcp"}, "authorization_response_iss_parameter_supported": true,
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RedirectURIs []string `json:"redirect_uris"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.RedirectURIs) == 0 {
			http.Error(w, "bad registration", 400)
			return
		}
		a.mu.Lock()
		for _, u := range req.RedirectURIs {
			a.register[u] = true
		}
		a.mu.Unlock()
		writeJSON(w, map[string]any{"client_id": "eicode-test", "redirect_uris": req.RedirectURIs,
			"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none"})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		redirect := q.Get("redirect_uri")
		a.mu.Lock()
		ok := a.register[redirect]
		a.mu.Unlock()
		if q.Get("client_id") != "eicode-test" || !ok || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" {
			http.Error(w, "bad authorize request", 400)
			return
		}
		code := fmt.Sprintf("code-%d", a.codesIssued.Add(1))
		a.mu.Lock()
		a.codes[code] = fakeCode{clientID: q.Get("client_id"), redirectURI: redirect, challenge: q.Get("code_challenge")}
		a.mu.Unlock()
		http.Redirect(w, r, redirect+"?"+url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {a.ts.URL}}.Encode(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			code := r.Form.Get("code")
			a.mu.Lock()
			c, ok := a.codes[code]
			delete(a.codes, code)
			a.mu.Unlock()
			verifier := r.Form.Get("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			if !ok || c.clientID != r.Form.Get("client_id") || c.redirectURI != r.Form.Get("redirect_uri") ||
				base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge {
				http.Error(w, `{"error":"invalid_grant"}`, 400)
				return
			}
			writeJSON(w, a.issue())
		case "refresh_token":
			a.mu.Lock()
			ok := a.refresh[r.Form.Get("refresh_token")]
			a.mu.Unlock()
			if !ok {
				http.Error(w, `{"error":"invalid_grant"}`, 400)
				return
			}
			a.refreshed.Add(1)
			writeJSON(w, a.issue())
		default:
			http.Error(w, `{"error":"unsupported_grant_type"}`, 400)
		}
	})
	a.ts = httptest.NewServer(mux)
	t.Cleanup(a.ts.Close)
	return a
}

func (a *fakeAuthServer) issue() map[string]any {
	n := a.issued.Add(1)
	access, refresh := fmt.Sprintf("access-%d", n), fmt.Sprintf("refresh-%d", n)
	ttl := time.Hour
	if a.first.CompareAndSwap(true, false) {
		ttl = a.firstTTL
	}
	a.mu.Lock()
	a.access[access] = time.Now().Add(ttl)
	a.refresh[refresh] = true
	a.mu.Unlock()
	return map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(ttl.Seconds()),
		"refresh_token": refresh, "scope": "mcp"}
}

func (a *fakeAuthServer) verify(_ context.Context, token string, _ *http.Request) (*sdkauth.TokenInfo, error) {
	a.mu.Lock()
	exp, ok := a.access[token]
	a.mu.Unlock()
	if !ok || time.Now().After(exp) {
		return nil, sdkauth.ErrInvalidToken
	}
	return &sdkauth.TokenInfo{Scopes: []string{"mcp"}, Expiration: exp}, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// browseAsBrowser 在测试里扮演浏览器:访问授权链接,拿到 302 后跟随到本地回调。
func browseAsBrowser(rawURL string) error {
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(rawURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return fmt.Errorf("授权端点应重定向,得到 %d", resp.StatusCode)
	}
	cb, err := resp.Location()
	if err != nil {
		return err
	}
	r2, err := http.Get(cb.String())
	if err != nil {
		return err
	}
	defer r2.Body.Close()
	if r2.StatusCode != 200 {
		return fmt.Errorf("回调应成功,得到 %d", r2.StatusCode)
	}
	return nil
}

func TestOAuthLoginRefreshLogout(t *testing.T) {
	as := newFakeAuthServer(t, time.Second)

	// 受保护的 MCP server:401 时带 WWW-Authenticate 指向受保护资源元数据。
	mcpSrv := newTestServer("secure", "secure server")
	prmURL := ""
	var mcpTS *httptest.Server
	mcpTS = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource" {
			// RFC 9728:resource 必须等于 MCP server 的地址
			writeJSON(w, map[string]any{"resource": mcpTS.URL, "authorization_servers": []string{as.ts.URL}, "scopes_supported": []string{"mcp"}})
			return
		}
		sdkauth.RequireBearerToken(as.verify, &sdkauth.RequireBearerTokenOptions{ResourceMetadataURL: prmURL})(
			sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return mcpSrv }, &sdkmcp.StreamableHTTPOptions{Stateless: true}),
		).ServeHTTP(w, r)
	}))
	defer mcpTS.Close()
	prmURL = mcpTS.URL + "/.well-known/oauth-protected-resource"

	oldOpen := openBrowser
	openBrowser = browseAsBrowser
	defer func() { openBrowser = oldOpen }()

	tokenFile := filepath.Join(t.TempDir(), "mcp-auth.json")
	s := spec("secure", "http")
	s.URL = mcpTS.URL
	m := New([]Spec{s}, Options{TokenFile: tokenFile, ClientVersion: "test"})
	defer m.Close()
	m.Start()
	m.WaitReady(context.Background(), 10*time.Second)

	// 未登录:状态为需要登录,调用不触发浏览器
	if st := statusOf(m, "secure"); st.State != StateNeedLogin {
		t.Fatalf("未登录应为需要登录: %+v", st)
	}
	if _, err := m.Call(context.Background(), "secure", "echo", nil); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("未登录调用应报 ErrLoginRequired: %v", err)
	}
	if as.issued.Load() != 0 {
		t.Fatalf("未登录不应签发令牌: %d", as.issued.Load())
	}

	// 登录:授权链接经 showURL 交给界面
	var shown string
	if err := m.Login(context.Background(), "secure", func(u string) { shown = u }); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if !strings.HasPrefix(shown, as.ts.URL+"/authorize?") {
		t.Fatalf("应显示授权服务器的授权链接: %s", shown)
	}
	if st := statusOf(m, "secure"); st.State != StateReady {
		t.Fatalf("登录后应就绪: %+v", st)
	}
	raw, err := os.ReadFile(tokenFile)
	if err != nil || !strings.Contains(string(raw), `"client_id": "eicode-test"`) || !strings.Contains(string(raw), "refresh-2") {
		t.Fatalf("令牌与注册结果应落盘: %v %s", err, raw)
	}
	res, err := m.Call(context.Background(), "secure", "echo", json.RawMessage(`{"text":"authed"}`))
	if err != nil || res.Text != "echo: authed" {
		t.Fatalf("登录后调用: %+v err=%v", res, err)
	}

	// 第一个令牌只有 1 秒:oauth2 库把 10 秒内过期的令牌视为过期并立即用 refresh_token 续期,
	// 所以登录后的第一次请求就走刷新,不重新登录、不再弹浏览器。
	if n, r := as.issued.Load(), as.refreshed.Load(); n != 2 || r != 1 {
		t.Fatalf("应恰好刷新一次(签发 2 个令牌),实际签发 %d、刷新 %d", n, r)
	}
	res, err = m.Call(context.Background(), "secure", "echo", json.RawMessage(`{"text":"refreshed"}`))
	if err != nil || res.Text != "echo: refreshed" {
		t.Fatalf("续期后应可调用: %+v err=%v", res, err)
	}
	if n := as.issued.Load(); n != 2 {
		t.Fatalf("有效期内不应再刷新,实际签发 %d", n)
	}

	// 重启后凭据仍有效:新建 Manager 直接可用
	m.Close()
	m2 := New([]Spec{s}, Options{TokenFile: tokenFile})
	m2.Start()
	defer m2.Close()
	m2.WaitReady(context.Background(), 10*time.Second)
	if st := statusOf(m2, "secure"); st.State != StateReady {
		t.Fatalf("已存令牌应直接就绪: %+v", st)
	}

	// 退出登录:凭据清除,状态回到需要登录
	if err := m2.Logout("secure"); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if st := statusOf(m2, "secure"); st.State != StateNeedLogin {
		t.Fatalf("退出后应为需要登录: %+v", st)
	}
	if _, err := m2.Call(context.Background(), "secure", "echo", nil); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("退出后调用: %v", err)
	}
	raw, _ = os.ReadFile(tokenFile)
	if strings.Contains(string(raw), "refresh-") {
		t.Fatalf("退出后凭据应从文件清除: %s", raw)
	}
	if err := m2.Login(context.Background(), "nope", nil); !errors.Is(err, ErrUnknownServer) {
		t.Fatalf("未知 server 登录: %v", err)
	}
}

// ---- 纯函数 ----

func TestToolNameAndIdentifier(t *testing.T) {
	if got := ToolName("coffee", "order_coffee"); got != "mcp__coffee__order_coffee" {
		t.Fatalf("ToolName: %s", got)
	}
	long := strings.Repeat("x", 70)
	got := ToolName("coffee", long)
	if len(got) > maxToolName || !strings.HasPrefix(got, "mcp__coffee__xxx") || !strings.Contains(got, "_") {
		t.Fatalf("超长名应截断加哈希后缀: %s (%d)", got, len(got))
	}
	if ToolName("coffee", long) != got || ToolName("coffee", long+"y") == got {
		t.Fatal("哈希后缀应稳定且区分不同工具")
	}
	if Identifier("a-b.c d") != "a_b_c_d" {
		t.Fatalf("Identifier: %s", Identifier("a-b.c d"))
	}
}

func TestCallResultMapping(t *testing.T) {
	imgDir := t.TempDir()
	png := base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	res := &sdkmcp.CallToolResult{Content: []sdkmcp.Content{
		&sdkmcp.TextContent{Text: "line1"},
		&sdkmcp.ImageContent{MIMEType: "image/png", Data: []byte(png)},
		&sdkmcp.EmbeddedResource{Resource: &sdkmcp.ResourceContents{URI: "file:///a", Text: "embedded text"}},
		&sdkmcp.EmbeddedResource{Resource: &sdkmcp.ResourceContents{URI: "file:///b", Blob: []byte("xy")}},
		&sdkmcp.ResourceLink{URI: "https://x", Name: "x"},
	}}
	got := callResult(res, imgDir)
	want := "line1\n[image: image/png, 9 B, saved to " + imgDir + "/"
	if got.IsError || len(got.Images) != 1 || got.Images[0].MIMEType != "image/png" || string(got.Images[0].Data) != "png-bytes" ||
		!strings.HasPrefix(got.Images[0].Path, filepath.Join(imgDir)) || !strings.Contains(got.Text, want) ||
		!strings.HasSuffix(got.Text, "\nembedded text\n[resource: file:///b (binary, 2 B) 未展示]\n[resource link: https://x · x]") {
		t.Fatalf("映射不符:\n%s\n%+v", got.Text, got.Images)
	}
	if saved, err := os.ReadFile(got.Images[0].Path); err != nil || string(saved) != "png-bytes" {
		t.Fatalf("临时副本不符: %v %q", err, saved)
	}
	if got := callResult(&sdkmcp.CallToolResult{StructuredContent: map[string]any{"a": 1}}, imgDir); got.Text != "{\n  \"a\": 1\n}" {
		t.Fatalf("无文本时应输出 structuredContent: %q", got.Text)
	}
	if got := callResult(&sdkmcp.CallToolResult{IsError: true}, imgDir); !got.IsError || got.Text != "" {
		t.Fatalf("isError 透传: %+v", got)
	}
}

func TestCallResultImageLimits(t *testing.T) {
	imgDir := t.TempDir()
	big := base64.StdEncoding.EncodeToString(make([]byte, MaxImageBytes+1))
	var content []sdkmcp.Content
	for i := 0; i < MaxImagesPerResult+2; i++ {
		content = append(content, &sdkmcp.ImageContent{MIMEType: "image/png", Data: []byte(base64.StdEncoding.EncodeToString([]byte("ok")))})
	}
	content = append(content, &sdkmcp.ImageContent{MIMEType: "image/png", Data: []byte(big)}, &sdkmcp.ImageContent{MIMEType: "image/png", Data: []byte("!!!not base64")})
	got := callResult(&sdkmcp.CallToolResult{Content: content}, imgDir)
	if len(got.Images) != MaxImagesPerResult {
		t.Fatalf("应恰好保留 %d 张: %d", MaxImagesPerResult, len(got.Images))
	}
	for _, want := range []string{"more than 20 images in one result", "exceeds the 5.0 MB limit", "invalid base64"} {
		if !strings.Contains(got.Text, want) {
			t.Fatalf("占位符应含 %q:\n%s", want, got.Text)
		}
	}
	// 总量上限:4 张 4.5 MB 的图,前三张 13.5 MB 放行,第四张超出 16 MB 总量
	mid := base64.StdEncoding.EncodeToString(make([]byte, 9<<19))
	content = nil
	for i := 0; i < 4; i++ {
		content = append(content, &sdkmcp.ImageContent{MIMEType: "image/png", Data: []byte(mid)})
	}
	got = callResult(&sdkmcp.CallToolResult{Content: content}, imgDir)
	if len(got.Images) != 3 || !strings.Contains(got.Text, "exceed the 16.0 MB total limit") {
		t.Fatalf("总量上限: %d 张\n%s", len(got.Images), got.Text)
	}
}

func TestMergeEnvAndLineWriter(t *testing.T) {
	t.Setenv("EICODE_TEST_MERGE", "outer")
	env := mergeEnv(map[string]string{"EICODE_TEST_MERGE": "inner", "ONLY": "1"})
	seen := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := seen[k]; dup {
			t.Fatalf("重复的环境变量 %s", k)
		}
		seen[k] = v
	}
	if seen["EICODE_TEST_MERGE"] != "inner" || seen["ONLY"] != "1" || !strings.Contains(strings.Join(env, "\n"), "PATH=") {
		t.Fatalf("应继承并覆盖: %v", env)
	}

	var lines []string
	w := &lineWriter{sink: func(l string) { lines = append(lines, l) }}
	fmt.Fprint(w, "a\nb")
	fmt.Fprint(w, "b\n\n")
	if strings.Join(lines, "|") != "a|bb" {
		t.Fatalf("按行且丢弃空行: %v", lines)
	}
	w.Write([]byte(strings.Repeat("x", maxLogLine+10)))
	if len(lines) != 3 || len(lines[2]) != maxLogLine {
		t.Fatalf("超长行应截断: %d %d", len(lines), len(lines[2]))
	}
}

func TestShortErrAndSummary(t *testing.T) {
	if got := shortErr(errors.New("first line\nsecond line")); got != "first line" {
		t.Fatalf("shortErr: %q", got)
	}
	if got := shortErr(errors.New(strings.Repeat("长", 250))); len([]rune(got)) != 200 {
		t.Fatalf("应截到 200 字符: %d", len([]rune(got)))
	}
	s := &ServerInfo{}
	if s.Summary() != "" {
		t.Fatal("无简介应为空")
	}
	s.Instructions = "  instr line 1\nline 2"
	if s.Summary() != "instr line 1" {
		t.Fatalf("Summary: %q", s.Summary())
	}
	s.Description = "desc"
	if s.Summary() != "desc" {
		t.Fatal("配置 description 优先")
	}
}

func TestUpsertAddsAndReplaces(t *testing.T) {
	f := newMemFactory()
	m := New([]Spec{spec("alpha", "stdio")}, Options{Transport: f.transport})
	m.Start()
	defer m.Close()
	m.WaitReady(context.Background(), 5*time.Second)
	before := f.connectCount("alpha")

	gamma := spec("gamma", "stdio")
	gamma.Description = "added later"
	if n := m.Upsert([]Spec{gamma}); n != 1 {
		t.Fatalf("Upsert 返回: %d", n)
	}
	m.WaitReady(context.Background(), 5*time.Second)
	if st := statusOf(m, "gamma"); st.State != StateReady || len(m.Statuses()) != 2 {
		t.Fatalf("新 server 应连接并出现在状态里: %+v", m.Statuses())
	}

	// 同名替换:关闭旧会话,按新声明重连
	replaced := spec("alpha", "stdio")
	replaced.Description = "project override"
	m.Upsert([]Spec{replaced})
	m.WaitReady(context.Background(), 5*time.Second)
	if st := statusOf(m, "alpha"); st.State != StateReady {
		t.Fatalf("替换后应重新就绪: %+v", st)
	}
	if f.connectCount("alpha") != before+1 || len(m.Statuses()) != 2 {
		t.Fatalf("替换应恰好重连一次且不重复登记: connects=%d statuses=%d", f.connectCount("alpha"), len(m.Statuses()))
	}
	for _, s := range m.Servers() {
		if s.Name == "alpha" && s.Description != "project override" {
			t.Fatalf("应使用新声明: %+v", s)
		}
	}
}
