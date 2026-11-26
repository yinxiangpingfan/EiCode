package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	sdkjsonrpc "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"eicode/internal/logx"
)

// server 一个 MCP server 的长生命周期客户端:会话句柄 + 工具目录 + 状态。
// 新版 HTTP 协议没有会话,这里的 session 只是 SDK 的句柄;stdio 则对应一个子进程。
type server struct {
	m         *Manager
	spec      Spec
	connectMu sync.Mutex // 串行化连接/重连,避免并发重复握手

	mu       sync.Mutex // 保护以下字段
	state    State
	errText  string
	session  *sdkmcp.ClientSession
	closer   io.Closer
	info     *ServerInfo
	closing  bool
	starting bool
}

func newServer(m *Manager, spec Spec) *server {
	s := &server{m: m, spec: spec, state: StateConnecting}
	if !spec.Enabled {
		s.state = StateDisabled
	}
	return s
}

// status 状态快照。
func (s *server) status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Name: s.spec.Name, State: s.state, Err: s.errText, Exposure: s.spec.Exposure}
	if st.Exposure == "" {
		st.Exposure = "codemode"
	}
	if s.info != nil {
		st.Tools = len(s.info.Tools)
	}
	return st
}

// currentInfo 当前工具目录(可为 nil)。
func (s *server) currentInfo() *ServerInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

func (s *server) setState(st State, errText string) {
	s.mu.Lock()
	s.state, s.errText = st, errText
	s.mu.Unlock()
	s.m.changed()
}

// connect 建立连接并刷新工具目录:握手/发现(SDK 内部先 server/discover 再回退 initialize)
// → tools/list → 替换旧会话。login 非 nil 时允许交互式 OAuth 登录。
// 失败时状态置为「需要登录」或「失败」,错误原样返回。
func (s *server) connect(ctx context.Context, login *loginFlow) error {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()
	if s.isClosing() {
		return errors.New("MCP server 已关闭")
	}
	s.mu.Lock()
	s.state, s.starting = StateConnecting, true
	s.mu.Unlock()
	s.m.changed()

	err := s.establish(ctx, login)
	s.mu.Lock()
	s.starting = false
	if err != nil {
		st := StateFailed
		if errors.Is(err, ErrLoginRequired) {
			st = StateNeedLogin
		}
		s.state, s.errText = st, shortErr(err)
	}
	s.mu.Unlock()
	if err != nil {
		logx.Usage().Info("MCP server 连接失败", "server", s.spec.Name, "err", err.Error())
		s.m.changed()
	}
	return err
}

func (s *server) establish(ctx context.Context, login *loginFlow) error {
	ctx, cancel := context.WithTimeout(ctx, s.spec.StartupTimeout)
	defer cancel()

	handler, err := s.m.newAuth(s.spec, login)
	if err != nil {
		return err
	}
	transport, closer, err := s.m.opts.Transport(s.m, s.spec, handler)
	if err != nil {
		return fmt.Errorf("创建传输层失败: %w", err)
	}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "eicode", Version: s.m.opts.ClientVersion}, &sdkmcp.ClientOptions{
		// 关闭默认宣告的 roots 能力,避免服务端反查;不设 sampling/elicitation 处理器,
		// 服务端此类请求由 SDK 以错误应答。
		Capabilities:           &sdkmcp.ClientCapabilities{},
		ToolListChangedHandler: func(ctx context.Context, _ *sdkmcp.ToolListChangedRequest) { s.refresh(ctx) },
		ProgressNotificationHandler: func(_ context.Context, req *sdkmcp.ProgressNotificationClientRequest) {
			logx.Dev().Debug("MCP progress", "server", s.spec.Name, "progress", req.Params.Progress, "total", req.Params.Total)
		},
	})
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		if closer != nil {
			closer.Close()
		}
		return err
	}
	info, err := s.loadInfo(ctx, session)
	if err != nil {
		_ = session.Close()
		if closer != nil {
			closer.Close()
		}
		return fmt.Errorf("获取工具列表失败: %w", err)
	}

	s.mu.Lock()
	old, oldCloser := s.session, s.closer
	s.session, s.closer, s.info = session, closer, info
	s.state, s.errText = StateReady, ""
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
		if oldCloser != nil {
			oldCloser.Close()
		}
	}
	go s.watch(session)
	version := ""
	if init := session.InitializeResult(); init != nil {
		version = init.ProtocolVersion
	}
	logx.Usage().Info("MCP server 就绪", "server", s.spec.Name, "tools", len(info.Tools), "protocol", version)
	s.m.changed()
	s.m.notifyChange(s.spec.Name, info)
	return nil
}

// loadInfo 从握手结果与 tools/list 组装目录。
func (s *server) loadInfo(ctx context.Context, session *sdkmcp.ClientSession) (*ServerInfo, error) {
	info := &ServerInfo{
		Name: s.spec.Name, Description: s.spec.Description,
		Exposure: s.spec.Exposure, AutoApprove: s.spec.AutoApprove,
	}
	if init := session.InitializeResult(); init != nil {
		info.Instructions = init.Instructions
		if init.ServerInfo != nil {
			info.ServerName, info.Version = init.ServerInfo.Name, init.ServerInfo.Version
		}
	}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		info.Tools = append(info.Tools, toolInfoOf(tool))
	}
	return info, nil
}

func toolInfoOf(tool *sdkmcp.Tool) ToolInfo {
	schema, _ := json.Marshal(tool.InputSchema)
	ti := ToolInfo{
		Name: tool.Name, Title: tool.Title, Description: tool.Description,
		InputSchema: schema, Destructive: true, // destructiveHint 缺省为 true
	}
	if a := tool.Annotations; a != nil {
		ti.ReadOnly = a.ReadOnlyHint
		if a.DestructiveHint != nil {
			ti.Destructive = *a.DestructiveHint
		}
		if ti.Title == "" {
			ti.Title = a.Title
		}
	}
	return ti
}

// refresh 重新拉取工具列表(list_changed 通知,或调用时发现目录过期)。
func (s *server) refresh(ctx context.Context) {
	s.mu.Lock()
	session := s.session
	s.mu.Unlock()
	if session == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.spec.StartupTimeout)
	defer cancel()
	info, err := s.loadInfo(ctx, session)
	if err != nil {
		logx.Dev().Info("MCP 刷新工具列表失败", "server", s.spec.Name, "err", err.Error())
		return
	}
	s.mu.Lock()
	s.info = info
	s.mu.Unlock()
	s.m.changed()
	s.m.notifyChange(s.spec.Name, info)
}

// watch 等待对端终止(子进程退出 / 旧版会话失效);断开后标记失败,下一次调用时惰性重连。
func (s *server) watch(session *sdkmcp.ClientSession) {
	err := session.Wait()
	_ = session.Close()
	s.mu.Lock()
	if s.closing || s.session != session {
		s.mu.Unlock()
		return
	}
	s.session, s.info = nil, nil
	s.state = StateFailed
	s.errText = "连接断开"
	if err != nil {
		s.errText += ": " + shortErr(err)
	}
	s.mu.Unlock()
	logx.Usage().Info("MCP server 断开", "server", s.spec.Name, "err", err)
	s.m.changed()
}

// call 调用一个工具;没有活会话时先惰性重连(需要登录/已禁用的除外),
// 调用途中发现连接已断时重连一次再试。
func (s *server) call(ctx context.Context, tool string, args json.RawMessage) (Result, error) {
	sess := s.activeSession()
	if sess == nil {
		if err := s.reconnect(ctx); err != nil {
			return Result{}, err
		}
		sess = s.activeSession()
	}
	res, err := s.callOnce(ctx, sess, tool, args)
	if err != nil && errors.Is(err, sdkmcp.ErrConnectionClosed) {
		s.mu.Lock()
		if s.session == sess {
			s.session, s.info = nil, nil
			s.state, s.errText = StateFailed, "连接断开"
		}
		s.mu.Unlock()
		if cerr := s.reconnect(ctx); cerr != nil {
			return Result{}, cerr
		}
		res, err = s.callOnce(ctx, s.activeSession(), tool, args)
	}
	return res, err
}

// reconnect 按状态决定是否重建连接。
func (s *server) reconnect(ctx context.Context) error {
	s.mu.Lock()
	st := s.state
	s.mu.Unlock()
	switch st {
	case StateNeedLogin:
		return ErrLoginRequired
	case StateDisabled:
		return ErrDisabled
	}
	return s.connect(ctx, nil)
}

func (s *server) activeSession() *sdkmcp.ClientSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

// callOnce 发出一次 tools/call;传输/协议错误作为 error 返回,工具自报的错误作为 Result.IsError。
func (s *server) callOnce(ctx context.Context, session *sdkmcp.ClientSession, tool string, args json.RawMessage) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, s.spec.Timeout)
	defer cancel()
	res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: tool, Arguments: arguments(args)})
	if err != nil {
		var wire *sdkjsonrpc.Error
		if errors.As(err, &wire) && wire.Code == sdkjsonrpc.CodeInvalidParams {
			// 工具不存在或参数不合法:目录可能已过期,顺手刷新。
			go s.refresh(context.WithoutCancel(ctx))
		}
		return Result{}, fmt.Errorf("调用 %s 失败: %w", tool, err)
	}
	if len(res.InputRequests) > 0 || res.RequestState != "" {
		return Result{}, fmt.Errorf("server 要求客户端补充输入(elicitation/sampling 等),eicode 暂不支持")
	}
	return callResult(res, s.m.imageDir()), nil
}

// arguments 空参数补成空对象;否则原样透传 JSON。
func arguments(args json.RawMessage) any {
	if len(strings.TrimSpace(string(args))) == 0 || string(args) == "null" {
		return map[string]any{}
	}
	return args
}

func (s *server) isClosing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

// drop 关闭当前会话(stdio 由 SDK 先关 stdin、2s 后 SIGTERM、再 SIGKILL);之后仍可重连。
func (s *server) drop() {
	s.mu.Lock()
	session, closer := s.session, s.closer
	s.session, s.closer, s.info = nil, nil, nil
	s.mu.Unlock()
	if session != nil {
		_ = session.Close()
	}
	if closer != nil {
		closer.Close()
	}
}

// close 退出登录或程序退出时使用:丢弃会话且不再重连。
func (s *server) close() {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.drop()
}

// shortErr 界面用的简短错误:首行,最多 200 个字符。
func shortErr(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) > 200 {
		r = append(r[:199], '…')
	}
	return string(r)
}
