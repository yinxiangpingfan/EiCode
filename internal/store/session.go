// Package store 实现 EiCode 的会话持久化:按项目分组的 JSONL 会话文件。
// 格式与降级规则的权威定义见本目录 SPEC.md。
package store

import (
	"bufio"
	"crypto/rand"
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

// Turn 一轮对话的完整记录。
type Turn struct {
	TS     time.Time
	User   string
	Blocks []llm.Block
	Usage  llm.Usage
	Err    string // 本轮失败时的错误摘要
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
	Kind string `json:"kind"` // thinking | text
	Text string `json:"text"`
}
type usageJSON struct {
	InputTokens  uint64 `json:"input_tokens"`
	OutputTokens uint64 `json:"output_tokens"`
	CachedTokens uint64 `json:"cached_tokens"`
	ElapsedMS    int64  `json:"elapsed_ms"`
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
	Type   string      `json:"type"`
	TS     string      `json:"ts"`
	User   string      `json:"user"`
	Blocks []blockJSON `json:"blocks,omitempty"`
	Usage  usageJSON   `json:"usage"`
	Error  string      `json:"error,omitempty"`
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
func (s *Session) AppendTurn(t Turn) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tj := turnJSON{
		Type: "turn",
		TS:   t.TS.Format(time.RFC3339),
		User: t.User,
		Usage: usageJSON{
			InputTokens:  t.Usage.InputTokens,
			OutputTokens: t.Usage.OutputTokens,
			CachedTokens: t.Usage.CachedTokens,
			ElapsedMS:    t.Usage.ElapsedMS,
		},
		Error: t.Err,
	}
	for _, b := range t.Blocks {
		kind := "text"
		if b.Kind == llm.BlockThinking {
			kind = "thinking"
		}
		tj.Blocks = append(tj.Blocks, blockJSON{Kind: kind, Text: b.Text})
	}

	// 历史更新(供下轮上下文):用户消息 + 有内容的助手消息
	s.History = append(s.History, llm.Message{
		Role:   llm.RoleUser,
		Blocks: []llm.Block{{Kind: llm.BlockText, Text: t.User}},
	})
	if len(t.Blocks) > 0 {
		s.History = append(s.History, llm.Message{Role: llm.RoleAssistant, Blocks: t.Blocks})
	}

	status := "ok"
	if t.Err != "" {
		status = "error"
	}
	logx.Usage().Info("turn",
		"session", s.ID,
		"model", s.Model,
		"in", t.Usage.InputTokens,
		"out", t.Usage.OutputTokens,
		"cached", t.Usage.CachedTokens,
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
		case "turn":
			var tj turnJSON
			if err := json.Unmarshal([]byte(line), &tj); err != nil {
				return false
			}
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
