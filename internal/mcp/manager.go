package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"

	"eicode/internal/logx"
)

// Options Manager 的装配参数。
type Options struct {
	Cwd           string            // stdio 子进程的工作目录
	ClientVersion string            // 握手时自报的 eicode 版本
	TokenFile     string            // OAuth 令牌文件(~/.eicode/mcp-auth.json);空 = 不支持 OAuth
	Transport     transportFactory  // nil = defaultTransport(测试可注入)
	BaseTransport http.RoundTripper // http 传输层的底层 RoundTripper(测试可注入)
	OAuthClient   *http.Client      // OAuth 元数据与令牌请求用的 HTTP 客户端
	ImageDir      string            // 工具结果里图片的临时副本目录;空 = os.TempDir()/eicode/images
}

// firstTurnWait 首个用户请求前等待 server 连接的上限。
const firstTurnWait = 5 * time.Second

// Manager 管理全部 MCP server:每个 server 一个长生命周期客户端,启动后异步连接,
// 断开后惰性重连;对外提供状态、工具目录与调用入口。
type Manager struct {
	opts    Options
	servers map[string]*server
	order   []string
	tokens  *tokenStore
	updates chan struct{}
	ctx     context.Context    // 启动与运行期加入的 server 的连接上下文
	cancel  context.CancelFunc // Close 时取消上面的上下文
	started bool

	mu       sync.Mutex
	onChange func(name string, info *ServerInfo) // 工具目录就绪/变化时的回调(可为 nil)
}

// New 按配置里的声明(含未启用的)创建 Manager;没配置 server 时也能正常工作。
func New(specs []Spec, opts Options) *Manager {
	if opts.Transport == nil {
		opts.Transport = defaultTransport
	}
	m := &Manager{
		opts: opts, servers: map[string]*server{}, updates: make(chan struct{}, 1),
	}
	if opts.TokenFile != "" {
		m.tokens = loadTokenStore(opts.TokenFile)
	}
	for _, spec := range specs {
		if _, dup := m.servers[spec.Name]; dup {
			continue
		}
		m.servers[spec.Name] = newServer(m, spec)
		m.order = append(m.order, spec.Name)
	}
	return m
}

// Start 异步连接全部启用的 server,立即返回;重复调用无效。
func (m *Manager) Start() {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	ctx, cancel := context.WithCancel(context.Background())
	m.ctx, m.cancel = ctx, cancel
	m.mu.Unlock()
	for _, name := range m.order {
		s := m.servers[name]
		if !s.spec.Enabled {
			continue
		}
		s.mu.Lock()
		s.starting, s.state = true, StateConnecting
		s.mu.Unlock()
		go func() {
			if err := s.connect(ctx, nil); err != nil && !errors.Is(err, context.Canceled) {
				logx.Dev().Debug("MCP 启动连接未成功", "server", s.spec.Name, "err", err.Error())
			}
		}()
	}
}

// Upsert 运行期加入或替换 server(项目级声明在 /trust 之后生效):同名替换会关闭旧会话,
// 新 server 在后台连接。Manager 尚未 Start 时只登记不连接。返回处理的数量。
func (m *Manager) Upsert(specs []Spec) int {
	var replaced []*server
	func() { // 关旧会话可能阻塞(等子进程退出),放在锁外做
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, spec := range specs {
			if old, ok := m.servers[spec.Name]; ok {
				replaced = append(replaced, old)
			} else {
				m.order = append(m.order, spec.Name)
			}
			s := newServer(m, spec)
			m.servers[spec.Name] = s
			if spec.Enabled && m.started {
				s.mu.Lock()
				s.starting, s.state = true, StateConnecting
				s.mu.Unlock()
				go func() {
					if err := s.connect(m.ctx, nil); err != nil && !errors.Is(err, context.Canceled) {
						logx.Dev().Debug("MCP 运行期连接未成功", "server", s.spec.Name, "err", err.Error())
					}
				}()
			}
		}
	}()
	for _, old := range replaced {
		old.close()
	}
	m.changed()
	return len(specs)
}

// Close 取消未完成的启动连接并关闭全部会话(stdio 子进程按关 stdin → SIGTERM → SIGKILL 退出)。
func (m *Manager) Close() {
	m.mu.Lock()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, name := range m.order {
		m.servers[name].close()
	}
}

// OnChange 设置工具目录变化回调:server 就绪、list_changed、目录刷新时调用,
// 参数为当前目录(从 Manager 的 goroutine 调用,实现方自行同步)。
func (m *Manager) OnChange(f func(name string, info *ServerInfo)) {
	m.mu.Lock()
	m.onChange = f
	m.mu.Unlock()
}

func (m *Manager) notifyChange(name string, info *ServerInfo) {
	m.mu.Lock()
	f := m.onChange
	m.mu.Unlock()
	if f != nil {
		f(name, info)
	}
}

// Updates 每次状态变化后收到一次信号(合并);供界面刷新 /mcp 与状态行。
func (m *Manager) Updates() <-chan struct{} { return m.updates }

// changed 状态变化:通知 Updates。
func (m *Manager) changed() {
	select {
	case m.updates <- struct{}{}:
	default:
	}
}

// Ready 返回首个用户请求前的等待句柄:最多等 firstTurnWait,直到没有 server 处于连接中。
func (m *Manager) Ready() func(ctx context.Context) error {
	return func(ctx context.Context) error {
		m.WaitReady(ctx, firstTurnWait)
		return nil
	}
}

// WaitReady 阻塞到全部启用的 server 都不再是「连接中」,或 ctx 结束,或超过 max。
func (m *Manager) WaitReady(ctx context.Context, max time.Duration) {
	if max <= 0 {
		return
	}
	deadline := time.NewTimer(max)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for m.anyConnecting() {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// anyConnecting 是否还有 server 在连接中。
func (m *Manager) anyConnecting() bool {
	for _, name := range m.order {
		s := m.servers[name]
		s.mu.Lock()
		busy := s.starting
		s.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

// Statuses 全部 server 的状态快照(按名称排序,含未启用的)。
func (m *Manager) Statuses() []Status {
	out := make([]Status, 0, len(m.order))
	for _, name := range m.order {
		out = append(out, m.servers[name].status())
	}
	return out
}

// Servers 已就绪 server 的目录(按名称排序;返回的是当前目录的引用,用时不要改)。
func (m *Manager) Servers() []*ServerInfo {
	var out []*ServerInfo
	for _, name := range m.order {
		if info := m.servers[name].currentInfo(); info != nil {
			out = append(out, info)
		}
	}
	return out
}

// Call 调用某个 server 的工具;没有活会话时惰性重连。
func (m *Manager) Call(ctx context.Context, server, tool string, args json.RawMessage) (Result, error) {
	s, ok := m.servers[server]
	if !ok {
		return Result{}, fmt.Errorf("%w: %s", ErrUnknownServer, server)
	}
	if !s.spec.Enabled {
		return Result{}, fmt.Errorf("%w: %s", ErrDisabled, server)
	}
	return s.call(ctx, tool, args)
}

// Login 对一个 http server 做 OAuth 登录:显示并打开授权链接,等待本地回调,成功后重建连接。
// 其它类型的 server(或已配置 Authorization 头的)不需要登录。
func (m *Manager) Login(ctx context.Context, name string, showURL func(string)) error {
	s, ok := m.servers[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownServer, name)
	}
	if !s.spec.UsesOAuth() {
		return fmt.Errorf("%s 不需要登录(仅未配置 Authorization 头的 http server 走 OAuth)", name)
	}
	if m.tokens == nil {
		return errors.New("OAuth 令牌存储未配置")
	}
	flow, err := newLoginFlow(showURL)
	if err != nil {
		return err
	}
	defer flow.close()
	return s.connect(ctx, flow)
}

// Logout 清除某个 server 的登录凭据并断开;之后的调用会提示需要登录。
func (m *Manager) Logout(name string) error {
	s, ok := m.servers[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownServer, name)
	}
	if m.tokens == nil {
		return errors.New("OAuth 令牌存储未配置")
	}
	if err := m.tokens.remove(name); err != nil {
		return err
	}
	s.drop()
	s.setState(StateNeedLogin, "已退出登录")
	return nil
}

// imageDir 图片临时副本目录(缺省系统临时目录下)。
func (m *Manager) imageDir() string {
	if m.opts.ImageDir != "" {
		return m.opts.ImageDir
	}
	return filepath.Join(os.TempDir(), "eicode", "images")
}

// newAuth 按声明决定是否挂 OAuth 处理器:只有未配置 Authorization 头的 http server 且配置了
// 令牌存储时才走 OAuth,其余直接连接(遇 401 就是普通的连接失败)。
func (m *Manager) newAuth(spec Spec, login *loginFlow) (sdkauth.OAuthHandler, error) {
	if !spec.UsesOAuth() || m.tokens == nil {
		return nil, nil
	}
	return newAuthHandler(spec, m.tokens, m.opts.OAuthClient, login)
}
