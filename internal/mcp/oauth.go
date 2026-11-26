package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"eicode/internal/logx"
)

// loginTimeout 等待用户在浏览器完成授权的上限。
const loginTimeout = 5 * time.Minute

// tokenStore ~/.eicode/mcp-auth.json:每个 server 的 OAuth 客户端注册结果与令牌(0600)。
type tokenStore struct {
	mu   sync.Mutex
	path string
	data tokenFile
}

type tokenFile struct {
	Servers map[string]savedToken `json:"servers"`
}

// savedToken 刷新令牌所需的全部信息:oauth2.Config 的字段 + 令牌本身。
type savedToken struct {
	Config savedConfig  `json:"config"`
	Token  oauth2.Token `json:"token"`
}

// savedConfig 刷新令牌所需的 oauth2.Config 字段;动态注册得到的 client_id 也靠它持久化
// (SDK 不暴露注册结果,只能在它交出令牌源的钩子里抓)。
type savedConfig struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret,omitempty"`
	AuthURL      string   `json:"auth_url"`
	TokenURL     string   `json:"token_url"`
	RedirectURL  string   `json:"redirect_url"`
	Scopes       []string `json:"scopes,omitempty"`
	AuthStyle    int      `json:"auth_style,omitempty"`
}

func savedFromConfig(c *oauth2.Config) savedConfig {
	return savedConfig{
		ClientID: c.ClientID, ClientSecret: c.ClientSecret, AuthURL: c.Endpoint.AuthURL,
		TokenURL: c.Endpoint.TokenURL, RedirectURL: c.RedirectURL, Scopes: c.Scopes, AuthStyle: int(c.Endpoint.AuthStyle),
	}
}

func (c savedConfig) config() *oauth2.Config {
	return &oauth2.Config{
		ClientID: c.ClientID, ClientSecret: c.ClientSecret, RedirectURL: c.RedirectURL, Scopes: c.Scopes,
		Endpoint: oauth2.Endpoint{AuthURL: c.AuthURL, TokenURL: c.TokenURL, AuthStyle: oauth2.AuthStyle(c.AuthStyle)},
	}
}

func loadTokenStore(path string) *tokenStore {
	s := &tokenStore{path: path, data: tokenFile{Servers: map[string]savedToken{}}}
	if raw, err := os.ReadFile(path); err == nil {
		var f tokenFile
		if json.Unmarshal(raw, &f) == nil && f.Servers != nil {
			s.data = f
		}
	}
	return s
}

func (s *tokenStore) get(name string) (savedToken, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.data.Servers[name]
	return t, ok
}

// put 写入并落盘;失败只记日志(登录与调用不因写盘失败而中断,下次再写)。
func (s *tokenStore) put(name string, t savedToken) {
	s.mu.Lock()
	s.data.Servers[name] = t
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		logx.Dev().Info("OAuth 令牌写入失败", "server", name, "err", err.Error())
	}
}

func (s *tokenStore) remove(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data.Servers, name)
	return s.saveLocked()
}

func (s *tokenStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// savingTokenSource 包装令牌源:每次拿到新令牌(含刷新)就持久化。
type savingTokenSource struct {
	base    oauth2.TokenSource
	store   *tokenStore
	name    string
	lastTok string
	lastExp time.Time
}

func newSavingTokenSource(base oauth2.TokenSource, store *tokenStore, name string) *savingTokenSource {
	return &savingTokenSource{base: base, store: store, name: name}
}

func (s *savingTokenSource) Token() (*oauth2.Token, error) {
	t, err := s.base.Token()
	if err != nil {
		return nil, err
	}
	if t != nil && (t.AccessToken != s.lastTok || !t.Expiry.Equal(s.lastExp)) {
		s.lastTok, s.lastExp = t.AccessToken, t.Expiry
		if prev, ok := s.store.get(s.name); ok {
			prev.Token = *t
			s.store.put(s.name, prev)
		}
	}
	return t, nil
}

// authHandler 包装 SDK 的授权码处理器。SDK 的传输层收到 401 就会调用 Authorize;
// 这里只在用户执行 /mcp login 后的那一次连接放行,其余情况返回 ErrLoginRequired,
// 保证启动过程永远不会弹浏览器。
type authHandler struct {
	inner sdkauth.OAuthHandler
	allow atomic.Bool
}

func (h *authHandler) TokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	return h.inner.TokenSource(ctx)
}

func (h *authHandler) Authorize(ctx context.Context, req *http.Request, resp *http.Response) error {
	if !h.allow.CompareAndSwap(true, false) {
		resp.Body.Close()
		return ErrLoginRequired
	}
	return h.inner.Authorize(ctx, req, resp)
}

// loginFlow 一次交互式登录:本地回环地址接收授权码;授权链接先交给界面显示,
// 再尝试用浏览器打开(打不开时用户仍可手动打开)。
type loginFlow struct {
	redirect string
	showURL  func(string)
	srv      *http.Server
	res      chan *sdkauth.AuthorizationResult
	err      chan error
}

func newLoginFlow(showURL func(string)) (*loginFlow, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("无法监听本地回调地址: %w", err)
	}
	f := &loginFlow{
		redirect: "http://" + ln.Addr().String() + "/callback",
		showURL:  showURL,
		res:      make(chan *sdkauth.AuthorizationResult, 1),
		err:      make(chan error, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", f.handleCallback)
	f.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = f.srv.Serve(ln) }()
	return f, nil
}

func (f *loginFlow) handleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		http.Error(w, "授权失败: "+e+" "+q.Get("error_description"), http.StatusBadRequest)
		select {
		case f.err <- fmt.Errorf("授权失败: %s %s", e, q.Get("error_description")):
		default:
		}
		return
	}
	code := q.Get("code")
	if code == "" {
		http.Error(w, "回调缺少授权码", http.StatusBadRequest)
		select {
		case f.err <- errors.New("回调缺少授权码"):
		default:
		}
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, `<!doctype html><html><body style="font-family:sans-serif;padding:2em">`+
		`<h2>EiCode: 登录成功</h2><p>可以关闭此页面,回到终端。</p></body></html>`)
	select {
	case f.res <- &sdkauth.AuthorizationResult{Code: code, State: q.Get("state"), Iss: q.Get("iss")}:
	default:
	}
}

// fetch 是 SDK 的 AuthorizationCodeFetcher:显示并打开授权链接,等待回调。
func (f *loginFlow) fetch(ctx context.Context, args *sdkauth.AuthorizationArgs) (*sdkauth.AuthorizationResult, error) {
	if f.showURL != nil {
		f.showURL(args.URL)
	}
	if err := openBrowser(args.URL); err != nil {
		logx.Dev().Info("打开浏览器失败,请手动打开授权链接", "err", err.Error())
	}
	select {
	case r := <-f.res:
		return r, nil
	case err := <-f.err:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(loginTimeout):
		return nil, fmt.Errorf("等待浏览器授权超时(%s)", loginTimeout)
	}
}

func (f *loginFlow) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = f.srv.Shutdown(ctx)
}

// openBrowser 用系统默认浏览器打开链接(测试里替换为模拟浏览器)。
var openBrowser = func(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

// newAuthHandler 为一个 server 构造带持久化的 OAuth 处理器。
// login 非 nil:这一次连接允许交互式登录(动态注册 + 本地回调);
// 否则只用已存令牌,遇 401 即报 ErrLoginRequired。
func newAuthHandler(spec Spec, store *tokenStore, client *http.Client, login *loginFlow) (*authHandler, error) {
	if store == nil {
		return nil, errors.New("OAuth 令牌存储未配置")
	}
	if client == nil {
		client = http.DefaultClient
	}
	redirect := "http://127.0.0.1/callback" // 非登录连接的占位:不会发生注册
	if login != nil {
		redirect = login.redirect
	}
	// 刷新令牌的上下文会随令牌源长期存活:用带 HTTP 客户端的后台上下文。
	refreshCtx := context.WithValue(context.Background(), oauth2.HTTPClient, client)
	cfg := &sdkauth.AuthorizationCodeHandlerConfig{
		Client:              client,
		RequestRefreshToken: true,
		DynamicClientRegistrationConfig: &sdkauth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				ClientName: "eicode", RedirectURIs: []string{redirect},
				GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
				TokenEndpointAuthMethod: "none",
			},
		},
		NewTokenSource: func(_ context.Context, oc *oauth2.Config, tok *oauth2.Token) (oauth2.TokenSource, error) {
			store.put(spec.Name, savedToken{Config: savedFromConfig(oc), Token: *tok})
			return newSavingTokenSource(oc.TokenSource(refreshCtx, tok), store, spec.Name), nil
		},
	}
	if login != nil {
		cfg.RedirectURL = login.redirect
		cfg.AuthorizationCodeFetcher = login.fetch
	} else {
		// SDK 要求必须有取码函数;非登录连接到不了这里(外层已拦),兜底仍拒绝。
		cfg.AuthorizationCodeFetcher = func(context.Context, *sdkauth.AuthorizationArgs) (*sdkauth.AuthorizationResult, error) {
			return nil, ErrLoginRequired
		}
	}
	if login == nil {
		if saved, ok := store.get(spec.Name); ok {
			oc := saved.Config.config()
			cfg.InitialTokenSource = newSavingTokenSource(oc.TokenSource(refreshCtx, &saved.Token), store, spec.Name)
		}
	}
	inner, err := sdkauth.NewAuthorizationCodeHandler(cfg)
	if err != nil {
		return nil, err
	}
	h := &authHandler{inner: inner}
	h.allow.Store(login != nil)
	return h, nil
}
