// Package store 实现 EiCode 的会话持久化:按项目分组的 JSONL 会话文件。
// 格式与降级规则的权威定义见本目录 SPEC.md。
package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"eicode/internal/compact"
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
	TS                   time.Time
	User                 string
	CompletesFirstPrompt bool        // this turn extends the already stored first prompt
	Blocks               []llm.Block // 兼容旧调用(仅读兼容)
	Messages             []llm.Message
	Compactions          []Compact
	L1Decisions          []compact.L1Decision
	Usage                llm.Usage
	Err                  string // 本轮失败时的错误摘要
	End                  string // 终止原因:done|capped|canceled|deadline|request_error|protocol_error;空 = 旧记录
}

// Session 一个会话:文件句柄 + 已恢复的历史。
type Session struct {
	mu        sync.Mutex
	ID        string
	StartedAt time.Time
	Cwd       string
	Provider  string
	Model     string

	path          string
	projectDir    string   // directory for new sessions from the startup cwd
	archiveCwd    string   // original cwd from the archive header
	file          *os.File // non-nil while holding the archive writer lock
	writeErr      error    // failed append ends disk recording for this session
	History       []llm.Message
	archivedTurns int
	firstPrompt   string // first_prompt without a matching finished turn
	decisions     []compact.L1Decision
	compactions   []Compact

	recoveryState
	customTitle      string         // /rename 的手工标题(可回放,重建 meta 不丢)
	activeWorktree   *WorktreeState // 当前会话活跃的托管 Worktree(可回放,供 --resume / /resume 恢复)
	activeWorktreeTS time.Time
	recovered        bool   // 本次打开经历过容错恢复,供 TUI 提示
	recoveryMsg      string // 提示文本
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
	L1Decisions          []compact.L1Decision `json:"l1_decisions,omitempty"`
	Type                 string               `json:"type"`
	TS                   string               `json:"ts"`
	User                 string               `json:"user"`
	CompletesFirstPrompt bool                 `json:"completes_first_prompt,omitempty"`
	Messages             []msgJSON            `json:"messages,omitempty"` // 新格式:本轮全部交换
	Blocks               []blockJSON          `json:"blocks,omitempty"`   // 旧格式字段(仅读兼容)
	Usage                usageJSON            `json:"usage"`
	Error                string               `json:"error,omitempty"`
	End                  string               `json:"end,omitempty"` // 终止原因(旧记录为空)
}

type firstPromptJSON struct {
	Type string `json:"type"`
	User string `json:"user"`
}

// envJSON 环境快照记录:会话首条系统级补充消息(独立于 turn,不计数轮次)。
type envJSON struct {
	Type    string  `json:"type"` // "env"
	Message msgJSON `json:"message"`
}

// worktreeJSON 托管 Worktree 切换记录（append-only）：不修改首行 meta.cwd。
type worktreeJSON struct {
	Type           string `json:"type"` // "worktree"
	TS             string `json:"ts"`
	Action         string `json:"action"` // "enter" | "exit"
	Name           string `json:"name"`
	Branch         string `json:"branch,omitempty"`
	Path           string `json:"path,omitempty"`
	OriginalBranch string `json:"original_branch,omitempty"`
	BaseCommit     string `json:"base_commit,omitempty"`
	Cleanup        string `json:"cleanup,omitempty"` // "removed" | "kept" | "branch_kept" (仅 exit)
}

// WorktreeState 描述会话当前活跃的托管 Worktree 状态（nil = 主仓库）。
type WorktreeState struct {
	Name           string
	Branch         string
	Path           string
	OriginalBranch string
	BaseCommit     string
}

// WorktreeRecord 描述一次进入或退出托管 Worktree 的事件记录。
type WorktreeRecord struct {
	TS             time.Time
	Action         string // "enter" | "exit"
	Name           string
	Branch         string
	Path           string
	OriginalBranch string
	BaseCommit     string
	Cleanup        string // "removed" | "kept" | "branch_kept"
}

// compactJSON 上下文压缩记录(append-only):不删除旧 turn,标记压缩边界。
// 回放时完整历史照常重建;发给 LLM 的有效上下文由 agent 从最新 compact 记录起拼装。
type compactJSON struct {
	Type     string    `json:"type"` // "compact"
	TS       string    `json:"ts"`
	Trigger  string    `json:"trigger"`          // auto | manual | overflow
	Summary  string    `json:"summary"`          // 正式摘要正文(不含 <analysis> 草稿)
	Before   int       `json:"before,omitempty"` // 压缩前估算 token
	After    int       `json:"after,omitempty"`  // 压缩后估算 token
	KeptFrom int       `json:"kept_from"`        // 保留近期原文在会话历史中的起始下标
	Messages []msgJSON `json:"messages"`         // 压缩后替换旧段的消息(摘要 + 边界 + 重注入)
}

// Compact 一次上下文压缩的持久化记录。
type Compact struct {
	TS       time.Time
	Trigger  string
	Summary  string
	Before   int
	After    int
	KeptFrom int
	Messages []llm.Message

	unverified bool // coordinates could not be established at the record boundary
	dividerAt  int  // corresponding index in the displayed transcript
}

// Compactions returns checkpoints with verified divider positions in History.
func (s *Session) Compactions() []Compact {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Compact
	for _, c := range s.compactions {
		if !c.unverified {
			c.KeptFrom = c.dividerAt
			out = append(out, c)
		}
	}
	return out
}

// ModelHistory returns the playable conversation projected through the latest
// valid checkpoint. rawOffset maps the suffix back to stable indices in the
// playable conversation, which equal History's indices for healthy archives.
func (s *Session) ModelHistory() (messages []llm.Message, rawOffset, syntheticPrefix int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.History
	if s.playable != nil {
		view = make([]llm.Message, len(s.playable))
		for i, raw := range s.playable {
			view[i] = s.History[raw]
		}
	}
	head := 0
	if len(view) > 0 && view[0].Origin == llm.OriginEnv {
		head = 1
	}
	for i := len(s.compactions) - 1; i >= s.compactionStart; i-- {
		c := s.compactions[i]
		if c.unverified || c.KeptFrom < head || c.KeptFrom > len(view) || len(c.Messages) == 0 {
			continue
		}
		if c.KeptFrom < len(view) && beginsToolResult(view[c.KeptFrom]) || danglingToolBlock(c.Messages) != "" {
			continue
		}
		prefix := head + len(c.Messages)
		out := make([]llm.Message, 0, prefix+len(view)-c.KeptFrom)
		out = append(out, view[:head]...)
		out = append(out, c.Messages...)
		out = append(out, view[c.KeptFrom:]...)
		return out, c.KeptFrom - prefix, prefix
	}
	return append([]llm.Message(nil), view...), 0, 0
}

// Recovered 报告本次打开是否经历过容错恢复,以及提示文本。
func (s *Session) Recovered() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recovered, s.recoveryMsg
}

// Archive 会话 JSONL 的路径(内存降级会话为空)。
func (s *Session) Archive() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path
}

// RawHistoryLen 原始历史长度(含被截断出模型视图的部分)。
func (s *Session) RawHistoryLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.History)
}

func beginsToolResult(m llm.Message) bool {
	for _, b := range m.Blocks {
		if b.Kind == llm.BlockToolResult {
			return true
		}
	}
	return false
}

// L1Decisions returns the frozen request previews saved alongside completed turns.
func (s *Session) L1Decisions() []compact.L1Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]compact.L1Decision(nil), s.decisions...)
}

func encodeCompact(c Compact) ([]byte, error) {
	cj := compactJSON{
		Type: "compact", TS: c.TS.Format(time.RFC3339), Trigger: c.Trigger, Summary: c.Summary,
		Before: c.Before, After: c.After, KeptFrom: c.KeptFrom,
	}
	for _, m := range c.Messages {
		cj.Messages = append(cj.Messages, toMsgJSON(m))
	}
	return json.Marshal(cj)
}

// AppendCompact saves an idle/manual checkpoint without changing the raw transcript.
func (s *Session) AppendCompact(c Compact) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := s.beginAppend()
	s.rememberCompact(c)
	if s.file == nil {
		return s.writeErr
	}
	line, err := encodeCompact(c)
	if err != nil {
		return s.stopWriting(fmt.Errorf("序列化 compact 失败: %w", err))
	}
	if err := s.appendRecords(append(append(prefix, line...), '\n')); err != nil {
		return err
	}
	s.updateIndexLocked()
	return nil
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

// ProjectKey 返回 cwd 对应的项目标识路径:Git 工作树根(仓库内任意子目录共用),
// 非 Git 目录为 cwd 本身。会话目录、信任标记与项目级记忆都以它为准。
func ProjectKey(cwd string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return cwd
	}
	root := strings.TrimSpace(string(out))
	if root == "" || !filepath.IsAbs(root) {
		return cwd
	}
	return root
}

// ProjectDir 返回项目数据目录 ~/.eicode/projects/<项目标识编码>(供权限信任标记等使用)。
// 传入的应是 ProjectKey 的结果(工作树根),而不是任意子目录。
func ProjectDir(projectKey string) (string, error) {
	root, err := Root()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", encodeCwd(projectKey)), nil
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

func newDraft(dir, cwd, provider, model string) *Session {
	return &Session{ID: newID(), Cwd: cwd, Provider: provider, Model: model, projectDir: dir}
}

// IsDraft reports whether this session is waiting to create its first archive.
func (s *Session) IsDraft() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isDraftLocked()
}

func (s *Session) isDraftLocked() bool {
	return s.projectDir != "" && s.path == "" && s.writeErr == nil
}

// StartFirstPrompt stores the first accepted prompt as part of creating the archive.
// On a disk error the prompt still becomes part of the in-memory conversation.
func (s *Session) StartFirstPrompt(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isDraftLocked() || !s.canRecordFirstPrompt(text) {
		return fmt.Errorf("只能为草稿保存首条非空提示词")
	}
	s.firstPrompt = text
	s.addMessages(legacyMessages(text, nil))
	if err := s.startArchiveLocked(); err != nil {
		return err
	}
	s.updateIndexLocked()
	return nil
}

// HasUnfinishedFirstPrompt reports a saved prompt before any finished turn.
func (s *Session) HasUnfinishedFirstPrompt() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstPrompt != "" && s.archivedTurns == 0
}

func (s *Session) canRecordFirstPrompt(text string) bool {
	return strings.TrimSpace(text) != "" && s.firstPrompt == "" && s.archivedTurns == 0 &&
		(len(s.History) == 0 || (len(s.History) == 1 && s.History[0].Origin == llm.OriginEnv))
}

// turnRemainder keeps the first prompt at the same replay index both before
// and after its final turn has been committed.
func (s *Session) turnRemainder(messages []llm.Message, completesFirstPrompt bool) ([]llm.Message, bool) {
	if completesFirstPrompt && s.firstPrompt != "" && s.archivedTurns == 0 && len(messages) > 0 && matchesFirstPrompt(messages[0], s.firstPrompt) {
		s.firstPrompt = ""
		return messages[1:], true
	}
	return messages, false
}

func matchesFirstPrompt(m llm.Message, text string) bool {
	return m.Role == llm.RoleUser && m.Origin == "" && len(m.Blocks) == 1 &&
		m.Blocks[0].Kind == llm.BlockText && m.Blocks[0].Text == text
}

func (s *Session) startArchiveLocked() error {
	if !s.isDraftLocked() {
		return s.writeErr
	}
	s.StartedAt = time.Now()
	if err := s.createArchiveLocked(); err != nil {
		s.writeErr = fmt.Errorf("会话归档创建失败(降级为内存会话): %w", err)
	}
	return s.writeErr
}

func (s *Session) createArchiveLocked() error {
	physical, err := filepath.EvalSymlinks(s.Cwd)
	if err != nil {
		return fmt.Errorf("无法确认会话目录: %w", err)
	}
	s.archiveCwd, err = filepath.Abs(physical)
	if err != nil {
		return err
	}
	header, err := json.Marshal(metaJSON{
		Type: "meta", ID: s.ID, StartedAt: s.StartedAt.Format(time.RFC3339),
		Cwd: s.archiveCwd, Provider: s.Provider, Model: s.Model, Version: Version,
	})
	if err != nil {
		return err
	}
	header = append(header, '\n')
	if len(s.History) != 0 && s.History[0].Origin == llm.OriginEnv {
		line, err := encodeEnv(s.History[0])
		if err != nil {
			return err
		}
		header = append(append(header, line...), '\n')
	}
	if s.customTitle != "" {
		line, err := encodeRename(s.customTitle)
		if err != nil {
			return err
		}
		header = append(append(header, line...), '\n')
	}
	if s.activeWorktree != nil {
		ts := s.activeWorktreeTS
		if ts.IsZero() {
			ts = s.StartedAt
		}
		line, err := encodeWorktree(WorktreeRecord{
			TS:             ts,
			Action:         "enter",
			Name:           s.activeWorktree.Name,
			Branch:         s.activeWorktree.Branch,
			Path:           s.activeWorktree.Path,
			OriginalBranch: s.activeWorktree.OriginalBranch,
			BaseCommit:     s.activeWorktree.BaseCommit,
		})
		if err != nil {
			return err
		}
		header = append(append(header, line...), '\n')
	}
	if s.firstPrompt != "" {
		line, err := json.Marshal(firstPromptJSON{Type: "first_prompt", User: s.firstPrompt})
		if err != nil {
			return err
		}
		header = append(append(header, line...), '\n')
	}
	if err := os.MkdirAll(s.projectDir, 0o755); err != nil {
		return err
	}
	name := fmt.Sprintf("session-%s-%s.jsonl", s.StartedAt.Format("20060102-150405"), s.ID)
	path := filepath.Join(s.projectDir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if err := lockArchive(f); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(header); err != nil {
		f.Close()
		return err
	}
	s.path, s.file, s.archiveEnd = path, f, int64(len(header))
	logx.Usage().Info("会话开始", "session", s.ID, "cwd", s.Cwd, "provider", s.Provider, "model", s.Model)
	return nil
}

// NewDraft closes the old archive and resets the session without creating a file.
// 当前活跃的托管 Worktree 状态在新草稿中保持继承，待首轮归档时自动落盘。
func (s *Session) NewDraft(provider, model string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if s.file != nil {
		err = s.file.Close()
		s.file = nil
	}
	var keptWT *WorktreeState
	if s.activeWorktree != nil {
		cp := *s.activeWorktree
		keptWT = &cp
	}
	keptTS := s.activeWorktreeTS
	s.resetMemory()
	s.activeWorktree, s.activeWorktreeTS = keptWT, keptTS
	s.Provider, s.Model = provider, model
	return err
}

// AppendTurn 追加一轮记录并更新历史;同时写使用日志摘要。
// 优先 Messages(新格式,含工具交换);旧字段 User/Blocks 仍接受(兼容)。
func (s *Session) AppendTurn(t Turn) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	archiveErr := s.startArchiveLocked()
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
		Error:       t.Err,
		End:         t.End,
		L1Decisions: t.L1Decisions,
	}
	for _, m := range t.Messages {
		mj := toMsgJSON(m)
		tj.Messages = append(tj.Messages, mj)
	}
	for _, b := range t.Blocks { // 兼容旧调用
		tj.Blocks = append(tj.Blocks, toBlockJSON(b))
	}

	prefix := s.beginAppend()
	msgs := t.Messages
	if len(msgs) == 0 {
		msgs = legacyMessages(t.User, t.Blocks)
	}
	msgs, tj.CompletesFirstPrompt = s.turnRemainder(msgs, t.CompletesFirstPrompt)
	s.addMessages(msgs)
	s.rememberDecisions(t.L1Decisions)
	for _, c := range t.Compactions {
		s.rememberCompact(c)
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
		return archiveErr
	}
	line, err := json.Marshal(tj)
	if err != nil {
		return s.stopWriting(fmt.Errorf("序列化 turn 失败: %w", err))
	}
	data := append(append(prefix, line...), '\n')
	for _, c := range t.Compactions {
		line, err := encodeCompact(c)
		if err != nil {
			return s.stopWriting(fmt.Errorf("序列化 compact 失败: %w", err))
		}
		data = append(append(data, line...), '\n')
	}
	if err := s.appendRecords(data); err != nil {
		return err
	}
	s.archivedTurns++
	s.updateIndexLocked()
	return nil
}

func (s *Session) updateIndexLocked() {
	if err := s.writeMetaLocked(); err != nil {
		logx.Dev().Info("写入会话元数据失败", "err", err.Error())
	}
}

// ArchivedTurns returns the saved turn count including turns replayed on resume.
func (s *Session) ArchivedTurns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.archivedTurns
}

// AppendEnv adds the environment snapshot to history, staging it on a draft
// until StartFirstPrompt or the first AppendTurn.
func (s *Session) AppendEnv(msg llm.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A recovered archive may have its environment snapshot after quarantined
	// raw messages. Avoid persisting it again when startup checks History[0].
	for i := 0; i < s.playableLen(); i++ {
		if s.History[s.playableIndex(i)].Origin == llm.OriginEnv {
			return nil
		}
	}
	prefix := s.beginAppend()
	s.addMessages([]llm.Message{msg})
	if s.file == nil {
		return s.writeErr
	}
	line, err := encodeEnv(msg)
	if err != nil {
		return s.stopWriting(fmt.Errorf("序列化 env 失败: %w", err))
	}
	if err := s.appendRecords(append(append(prefix, line...), '\n')); err != nil {
		return err
	}
	s.updateIndexLocked()
	return nil
}

func encodeEnv(msg llm.Message) ([]byte, error) {
	return json.Marshal(envJSON{Type: "env", Message: toMsgJSON(msg)})
}

func encodeWorktree(rec WorktreeRecord) ([]byte, error) {
	ts := rec.TS
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return json.Marshal(worktreeJSON{
		Type:           "worktree",
		TS:             ts.Format(time.RFC3339),
		Action:         rec.Action,
		Name:           rec.Name,
		Branch:         rec.Branch,
		Path:           rec.Path,
		OriginalBranch: rec.OriginalBranch,
		BaseCommit:     rec.BaseCommit,
		Cleanup:        rec.Cleanup,
	})
}

// ActiveWorktree 返回会话记录中当前活跃的托管 Worktree 副本（不在 Worktree 中返回 nil）。
func (s *Session) ActiveWorktree() *WorktreeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeWorktree == nil {
		return nil
	}
	cp := *s.activeWorktree
	return &cp
}

// SetDraftWorktree 在未归档草稿态下按协调器确认的活跃 Worktree 覆盖内存状态（已归档会话不做修改）。
// state 为 nil 时清除草稿中继承的旧 Worktree 状态，避免恢复失败后 /new 把失效目录写入新归档。
func (s *Session) SetDraftWorktree(state *WorktreeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		return
	}
	if state == nil {
		s.activeWorktree = nil
		s.activeWorktreeTS = time.Time{}
		return
	}
	cp := *state
	s.activeWorktree = &cp
	if s.activeWorktreeTS.IsZero() {
		s.activeWorktreeTS = time.Now().UTC()
	}
}

// AppendWorktree 追加一条进入或退出托管 Worktree 的事件记录（append-only）。
// 草稿态仅更新内存，待首次归档时连同 header 一起落盘；已归档会话立即追加到 JSONL。
func (s *Session) AppendWorktree(rec WorktreeRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec.Action != "enter" && rec.Action != "exit" {
		return fmt.Errorf("无效的 worktree 动作 %q", rec.Action)
	}
	if rec.Action == "enter" && strings.TrimSpace(rec.Name) == "" {
		return fmt.Errorf("worktree enter 记录缺少名称")
	}
	if rec.TS.IsZero() {
		rec.TS = time.Now().UTC()
	}
	if rec.Action == "enter" {
		s.activeWorktree = &WorktreeState{
			Name:           rec.Name,
			Branch:         rec.Branch,
			Path:           rec.Path,
			OriginalBranch: rec.OriginalBranch,
			BaseCommit:     rec.BaseCommit,
		}
		s.activeWorktreeTS = rec.TS
	} else {
		s.activeWorktree = nil
		s.activeWorktreeTS = time.Time{}
	}
	prefix := s.beginAppend()
	if s.file == nil {
		return s.writeErr
	}
	line, err := encodeWorktree(rec)
	if err != nil {
		return s.stopWriting(fmt.Errorf("序列化 worktree 记录失败: %w", err))
	}
	if err := s.appendRecords(append(append(prefix, line...), '\n')); err != nil {
		return err
	}
	s.updateIndexLocked()
	return nil
}

// appendRecords is called with the session lock and the archive writer lock.
// A failed append ends disk recording because later indices include memory-only messages.
func (s *Session) appendRecords(data []byte) error {
	info, err := s.file.Stat()
	if err != nil {
		return s.stopWriting(fmt.Errorf("读取会话文件状态失败: %w", err))
	}
	current, err := os.Lstat(s.path)
	if err != nil {
		return s.stopWriting(fmt.Errorf("无法确认会话文件路径: %w", err))
	}
	if info.Size() != s.archiveEnd || !os.SameFile(info, current) {
		return s.stopWriting(fmt.Errorf("会话文件已在外部改变，后续记录仅保存在内存"))
	}
	if _, err := s.file.Write(data); err != nil {
		return s.stopWriting(fmt.Errorf("写入会话文件失败，后续记录仅保存在内存: %w", err))
	}
	s.archiveEnd += int64(len(data))
	return nil
}

// stopWriting prevents later raw indexes from being written past a missing record.
// The running session retains its complete history in memory.
func (s *Session) stopWriting(err error) error {
	s.writeErr = err
	if closeErr := s.file.Close(); closeErr != nil {
		logx.Dev().Info("关闭会话文件失败", "err", closeErr.Error())
	}
	s.file = nil
	return err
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
	s.StartedAt = time.Time{}
	s.path, s.archiveCwd = "", ""
	s.History = nil
	s.archivedTurns = 0
	s.firstPrompt = ""
	s.compactions = nil
	s.decisions = nil
	s.writeErr = nil
	s.recoveryState = recoveryState{}
	s.customTitle, s.recovered, s.recoveryMsg = "", false, ""
	s.activeWorktree = nil
	s.activeWorktreeTS = time.Time{}
}
