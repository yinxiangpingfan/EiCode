// Package store 实现 EiCode 的会话持久化:按项目分组的 JSONL 会话文件。
// 格式与降级规则的权威定义见本目录 SPEC.md。
package store

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"eicode/internal/llm"
	"eicode/internal/logx"
)

// Version EiCode 版本,写入会话 meta。
const Version = "0.1.0"

// rootOverride 测试用:覆盖 ~/.eicode 根目录。
var rootOverride string

// Turn 一轮对话的完整记录。Messages 为本轮全部消息交换(含工具轮);
// 旧字段 User/Blocks 保留向后兼容(旧调用/旧文件),有 Messages 时优先。
type Turn struct {
	TS       time.Time
	User     string
	Blocks   []llm.Block // 兼容旧调用
	Messages []llm.Message
	Usage    llm.Usage
	Err      string // 本轮失败时的错误摘要
	End      string // 终止原因:done|capped|canceled|deadline|request_error|protocol_error;空 = 旧记录
}

// Session 一个会话:文件句柄 + 已恢复的历史。
type Session struct {
	mu        sync.Mutex
	ID        string
	StartedAt time.Time
	Cwd       string
	Provider  string
	Model     string

	path    string
	file    *os.File // nil = 内存降级模式
	History []llm.Message
}

// wire 类型(JSONL 行)
type blockJSON struct {
	Kind      string `json:"kind"` // thinking | text | tool_use | tool_result
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"` // anthropic 思考签名 / responses encrypted reasoning
	Redacted  bool   `json:"redacted,omitempty"`  // anthropic redacted_thinking
	// tool_use
	ToolID    string          `json:"tool_id,omitempty"`
	ToolName  string          `json:"tool_name,omitempty"`
	ToolInput json.RawMessage `json:"tool_input,omitempty"`
	// tool_result
	Content    string           `json:"content,omitempty"`
	IsError    bool             `json:"is_error,omitempty"`
	Diff       string           `json:"diff,omitempty"`
	PermRuleID string           `json:"perm_rule,omitempty"`   // 决策证据:生效判定 id
	PermReason string           `json:"perm_reason,omitempty"` // 决策证据:判定原因(仅拒绝/询问时有)
	Calls      []llm.NestedCall `json:"calls,omitempty"`       // 复合工具内部的嵌套调用(codemode)
	Spill      string           `json:"spill,omitempty"`       // 超限结果的完整输出落盘路径
	Images     []imageJSON      `json:"images,omitempty"`      // 工具结果里的图片(base64 内联)
}

// imageJSON 会话文件里的一张图片:类型与 base64 数据内联,临时副本路径仅供展示。
type imageJSON struct {
	MIME string `json:"mime"`
	Data string `json:"data"`
	Path string `json:"path,omitempty"`
}

func toMsgJSON(m llm.Message) msgJSON {
	mj := msgJSON{Role: string(m.Role), Origin: m.Origin}
	for _, b := range m.Blocks {
		mj.Blocks = append(mj.Blocks, toBlockJSON(b))
	}
	return mj
}

func fromMsgJSON(mj msgJSON) llm.Message {
	var blocks []llm.Block
	for _, bj := range mj.Blocks {
		blocks = append(blocks, fromBlockJSON(bj))
	}
	return llm.Message{Role: llm.Role(mj.Role), Origin: mj.Origin, Blocks: blocks}
}

func toBlockJSON(b llm.Block) blockJSON {
	j := blockJSON{Kind: "text", Text: b.Text, Signature: b.Signature, Redacted: b.Redacted}
	switch b.Kind {
	case llm.BlockThinking:
		j.Kind = "thinking"
	case llm.BlockToolUse:
		j.Kind = "tool_use"
		j.Text = ""
		if b.ToolUse != nil {
			j.ToolID = b.ToolUse.ID
			j.ToolName = b.ToolUse.Name
			j.ToolInput = b.ToolUse.Input
		}
	case llm.BlockToolResult:
		j.Kind = "tool_result"
		j.Text = ""
		if b.ToolResult != nil {
			j.ToolID = b.ToolResult.ToolID
			j.ToolName = b.ToolResult.Name
			j.Content = b.ToolResult.Content
			j.IsError = b.ToolResult.IsError
			j.Diff = b.ToolResult.Diff
			j.PermRuleID = b.ToolResult.PermRuleID
			j.PermReason = b.ToolResult.PermReason
			j.Calls = b.ToolResult.Calls
			j.Spill = b.ToolResult.Spill
			for _, img := range b.ToolResult.Images {
				j.Images = append(j.Images, imageJSON{MIME: img.MIMEType, Data: base64.StdEncoding.EncodeToString(img.Data), Path: img.Path})
			}
		}
	}
	return j
}

func fromBlockJSON(j blockJSON) llm.Block {
	b := llm.Block{Text: j.Text, Signature: j.Signature, Redacted: j.Redacted}
	switch j.Kind {
	case "thinking":
		b.Kind = llm.BlockThinking
	case "tool_use":
		b.Kind = llm.BlockToolUse
		b.ToolUse = &llm.ToolUse{ID: j.ToolID, Name: j.ToolName, Input: j.ToolInput}
	case "tool_result":
		b.Kind = llm.BlockToolResult
		b.ToolResult = &llm.ToolResult{ToolID: j.ToolID, Name: j.ToolName, Content: j.Content, IsError: j.IsError, Diff: j.Diff, PermRuleID: j.PermRuleID, PermReason: j.PermReason, Calls: j.Calls, Spill: j.Spill, Images: imagesFrom(j.Images)}
	default:
		b.Kind = llm.BlockText
	}
	return b
}

// imagesFrom 会话文件里的图片记录 → 内存形态(解码失败或类型为空的条目跳过)。
func imagesFrom(js []imageJSON) []llm.Image {
	var out []llm.Image
	for _, j := range js {
		data, err := base64.StdEncoding.DecodeString(j.Data)
		if err != nil || j.MIME == "" {
			continue
		}
		out = append(out, llm.Image{MIMEType: j.MIME, Data: data, Path: j.Path})
	}
	return out
}

type msgJSON struct {
	Role   string      `json:"role"`
	Origin string      `json:"origin,omitempty"` // "" = 真实用户输入;env=环境快照;reminder=运行时补充
	Blocks []blockJSON `json:"blocks"`
}
type usageJSON struct {
	InputTokens      uint64 `json:"input_tokens"`
	OutputTokens     uint64 `json:"output_tokens"`
	CachedTokens     uint64 `json:"cached_tokens"`
	CacheWriteTokens uint64 `json:"cache_write_tokens"`
	ElapsedMS        int64  `json:"elapsed_ms"`
}
type metaJSON struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	StartedAt string `json:"started_at"`
	Cwd       string `json:"cwd"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Version   string `json:"version"`
}
type turnJSON struct {
	Type     string      `json:"type"`
	TS       string      `json:"ts"`
	User     string      `json:"user"`
	Messages []msgJSON   `json:"messages,omitempty"` // 新格式:本轮全部交换
	Blocks   []blockJSON `json:"blocks,omitempty"`   // 旧格式字段(仅读兼容)
	Usage    usageJSON   `json:"usage"`
	Error    string      `json:"error,omitempty"`
	End      string      `json:"end,omitempty"` // 终止原因(旧记录为空)
}

// envJSON 环境快照记录:会话首条系统级补充消息(独立于 turn,不计数轮次)。
type envJSON struct {
	Type    string  `json:"type"` // "env"
	Message msgJSON `json:"message"`
}

// Root 返回 EiCode 数据根目录 ~/.eicode。
func Root() (string, error) {
	if rootOverride != "" {
		return rootOverride, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法确定用户主目录: %w", err)
	}
	return filepath.Join(home, ".eicode"), nil
}

// ProjectDir 返回项目数据目录 ~/.eicode/projects/<cwd编码>(供权限信任标记等使用)。
func ProjectDir(cwd string) (string, error) {
	root, err := Root()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", encodeCwd(cwd)), nil
}

// encodeCwd 项目路径编码:非字母数字一律替换为 '-'(对齐 Claude Code 先例)。
func encodeCwd(cwd string) string {
	re := regexp.MustCompile(`[^A-Za-z0-9]`)
	return re.ReplaceAllString(cwd, "-")
}

// newID 生成短随机 id。
func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Open 打开 cwd 所属项目的最近会话;没有则新建。
// 返回的 Session 始终可用;文件层失败时降级为内存会话,错误仅作摘要提示。
func Open(cwd, provider, model string) (*Session, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "projects", encodeCwd(cwd))
	if s := loadLatest(dir, cwd, provider, model); s != nil {
		logx.Usage().Info("会话恢复", "session", s.ID, "turns", len(s.History)/2)
		return s, nil
	}
	return create(dir, cwd, provider, model)
}

// create 新建会话文件并写入 meta 行。
func create(dir, cwd, provider, model string) (*Session, error) {
	s := &Session{
		ID:        newID(),
		StartedAt: time.Now(),
		Cwd:       cwd,
		Provider:  provider,
		Model:     model,
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.path = ""
		s.file = nil
		return s, fmt.Errorf("会话目录创建失败(降级为内存会话): %w", err)
	}
	name := fmt.Sprintf("session-%s-%s.jsonl", time.Now().Format("20060102-150405"), s.ID)
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return s, fmt.Errorf("会话文件创建失败(降级为内存会话): %w", err)
	}
	meta, err := json.Marshal(metaJSON{
		Type: "meta", ID: s.ID, StartedAt: s.StartedAt.Format(time.RFC3339),
		Cwd: cwd, Provider: provider, Model: model, Version: Version,
	})
	if err == nil {
		_, err = f.Write(append(meta, '\n'))
	}
	if err != nil {
		f.Close()
		return s, fmt.Errorf("会话 meta 写入失败(降级为内存会话): %w", err)
	}
	s.path, s.file = path, f
	logx.Usage().Info("会话开始", "session", s.ID, "cwd", cwd, "provider", provider, "model", model)
	return s, nil
}

// NewFile 在同项目下开一个新会话文件(旧文件保留)。
func (s *Session) NewFile() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	root, err := Root()
	if err != nil {
		s.resetMemory()
		return err
	}
	dir := filepath.Join(root, "projects", encodeCwd(s.Cwd))
	n, err := create(dir, s.Cwd, s.Provider, s.Model)
	if err != nil {
		s.resetMemory()
		return err
	}
	s.ID, s.StartedAt, s.path, s.file, s.History = n.ID, n.StartedAt, n.path, n.file, nil
	return nil
}

// AppendTurn 追加一轮记录并更新历史;同时写使用日志摘要。
// 优先 Messages(新格式,含工具交换);旧字段 User/Blocks 仍接受(兼容)。
func (s *Session) AppendTurn(t Turn) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tj := turnJSON{
		Type: "turn",
		TS:   t.TS.Format(time.RFC3339),
		User: t.User,
		Usage: usageJSON{
			InputTokens:      t.Usage.InputTokens,
			OutputTokens:     t.Usage.OutputTokens,
			CachedTokens:     t.Usage.CachedTokens,
			CacheWriteTokens: t.Usage.CacheWriteTokens,
			ElapsedMS:        t.Usage.ElapsedMS,
		},
		Error: t.Err,
		End:   t.End,
	}
	for _, m := range t.Messages {
		mj := toMsgJSON(m)
		tj.Messages = append(tj.Messages, mj)
	}
	for _, b := range t.Blocks { // 兼容旧调用
		tj.Blocks = append(tj.Blocks, toBlockJSON(b))
	}

	// 历史更新(供下轮上下文)
	if len(t.Messages) > 0 {
		s.History = append(s.History, t.Messages...)
	} else {
		s.History = append(s.History, llm.Message{
			Role:   llm.RoleUser,
			Blocks: []llm.Block{{Kind: llm.BlockText, Text: t.User}},
		})
		if len(t.Blocks) > 0 {
			s.History = append(s.History, llm.Message{Role: llm.RoleAssistant, Blocks: t.Blocks})
		}
	}

	status := "ok"
	if t.Err != "" {
		status = "error"
	} else if t.End != "" && t.End != "done" {
		status = t.End
	}
	logx.Usage().Info("turn",
		"session", s.ID,
		"model", s.Model,
		"in", t.Usage.InputTokens,
		"out", t.Usage.OutputTokens,
		"cached", t.Usage.CachedTokens,
		"cache_write", t.Usage.CacheWriteTokens,
		"ms", t.Usage.ElapsedMS,
		"status", status,
	)

	if s.file == nil {
		return nil // 内存降级:只更新历史
	}
	line, err := json.Marshal(tj)
	if err != nil {
		return fmt.Errorf("序列化 turn 失败: %w", err)
	}
	if _, err := s.file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("写入会话文件失败: %w", err)
	}
	return nil
}

// AppendEnv 追加环境快照记录并置入历史(应在任何 turn 之前调用;会话首条)。
// 文件层失败时仍更新内存历史,错误仅作提示(与 AppendTurn 同风格)。
func (s *Session) AppendEnv(msg llm.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.History = append(s.History, msg)
	if s.file == nil {
		return nil // 内存降级:只更新历史
	}
	line, err := json.Marshal(envJSON{Type: "env", Message: toMsgJSON(msg)})
	if err != nil {
		return fmt.Errorf("序列化 env 失败: %w", err)
	}
	if _, err := s.file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("写入会话文件失败: %w", err)
	}
	return nil
}

// Close 关闭文件句柄。
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

func (s *Session) resetMemory() {
	s.ID = newID()
	s.StartedAt = time.Now()
	s.path = ""
	s.History = nil
}

// loadLatest 读取目录里最新的会话文件;不可解析则返回 nil(交给 create)。
func loadLatest(dir, cwd, provider, model string) *Session {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "session-") && strings.HasSuffix(e.Name(), ".jsonl") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // 文件名含时间戳,字典序即时间序

	path := filepath.Join(dir, names[0])
	s := &Session{Cwd: cwd, path: path, History: nil}
	if !s.replay() {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil
	}
	s.file = f
	// meta 缺失/损坏但内容可解析:补齐内存字段
	if s.ID == "" {
		s.ID = strings.TrimSuffix(strings.TrimPrefix(names[0], "session-"), ".jsonl")
	}
	if s.Provider == "" {
		s.Provider = provider
	}
	if s.Model == "" {
		s.Model = model
	}
	return s
}

// replay 逐行重建会话元数据与历史;结构损坏即放弃恢复(返回 false)。
func (s *Session) replay() bool {
	f, err := os.Open(s.path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &head); err != nil || head.Type == "" {
			return false
		}
		switch head.Type {
		case "meta":
			var m metaJSON
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				return false
			}
			s.ID = m.ID
			if t, err := time.Parse(time.RFC3339, m.StartedAt); err == nil {
				s.StartedAt = t
			}
			s.Cwd = m.Cwd
			s.Provider = m.Provider
			s.Model = m.Model
		case "env":
			var ej envJSON
			if err := json.Unmarshal([]byte(line), &ej); err != nil {
				return false
			}
			s.History = append(s.History, fromMsgJSON(ej.Message))
		case "turn":
			var tj turnJSON
			if err := json.Unmarshal([]byte(line), &tj); err != nil {
				return false
			}
			if len(tj.Messages) > 0 {
				// 新格式:本轮全部消息交换照原序重建
				for _, mj := range tj.Messages {
					s.History = append(s.History, fromMsgJSON(mj))
				}
				continue
			}
			// 旧格式:user + assistant(blocks)
			var blocks []llm.Block
			for _, b := range tj.Blocks {
				k := llm.BlockText
				if b.Kind == "thinking" {
					k = llm.BlockThinking
				}
				blocks = append(blocks, llm.Block{Kind: k, Text: b.Text})
			}
			s.History = append(s.History, llm.Message{
				Role:   llm.RoleUser,
				Blocks: []llm.Block{{Kind: llm.BlockText, Text: tj.User}},
			})
			if len(blocks) > 0 {
				s.History = append(s.History, llm.Message{Role: llm.RoleAssistant, Blocks: blocks})
			}
		default:
			return false // 未知记录类型:格式不认识,不盲目覆盖
		}
	}
	return sc.Err() == nil
}
