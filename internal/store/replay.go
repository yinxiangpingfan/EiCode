package store

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"eicode/internal/compact"
	"eicode/internal/llm"
)

type recoveryState struct {
	// Each entry maps a playable message index to History. A nil map means
	// identity. A non-nil empty map represents an empty safe prefix.
	playable        []int
	compactionStart int    // checkpoints before the last dangling turn are stale
	blocked         bool   // discard subsequent turns until a verified repair
	needsRepair     bool   // coordinates are untrusted until a new baseline
	tailSeparator   string // append-only isolation of an unterminated last line
	archiveEnd      int64
}

// repairJSON establishes the coordinate system for subsequent records. Replay
// computes the prefix itself. The marker must agree with both of its lengths
// and the position of the marker in this archive before it can resume replay.
type repairJSON struct {
	Type        string `json:"type"`
	Version     int    `json:"version"`
	ID          string `json:"id"`
	Offset      int64  `json:"archive_offset"`
	RawLen      *int   `json:"raw_len"`
	PlayableLen *int   `json:"playable_len"`
}

// beginAppend runs before updating the in-memory history. This baseline refers
// to the already replayed playable prefix, even when that prefix is empty.
func (s *Session) beginAppend() []byte {
	if !s.needsRepair {
		return nil
	}
	var prefix []byte
	if s.file != nil {
		rawLen, playableLen := len(s.History), s.playableLen()
		mark := repairJSON{Type: "repair", Version: 1, ID: s.ID,
			Offset: s.archiveEnd + int64(len(s.tailSeparator)), RawLen: &rawLen, PlayableLen: &playableLen}
		line, _ := json.Marshal(mark) // only strings and integers
		prefix = append(append([]byte(s.tailSeparator), line...), '\n')
	}
	s.needsRepair, s.blocked, s.tailSeparator = false, false, ""
	return prefix
}

type replayReport struct {
	badLines               int
	truncateReason         string
	incompleteTail         bool
	firstPromptMergeFailed bool
}

func (s *Session) applyReport(rep replayReport) {
	var parts []string
	if rep.badLines > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 条损坏记录", rep.badLines))
	}
	if rep.firstPromptMergeFailed {
		parts = append(parts, "首条提示词合并失败，保留可读记录并忽略未核验的 L1 决策和压缩检查点")
	}
	if rep.truncateReason != "" {
		parts = append(parts, "模型上下文截到完整工具调用边界，原始记录保留供查看（"+rep.truncateReason+"）")
	}
	if rep.incompleteTail {
		parts = append(parts, "忽略末尾的半行记录")
	}
	s.recovered = len(parts) > 0
	s.recoveryMsg = strings.Join(parts, "；")
}

// replay starts after the verified header. A malformed line can be skipped
// without dropping later independent turns. A dangling turn instead blocks
// the rest of its segment until a validated repair record opens a new one.
func (s *Session) replay(r *bufio.Reader) (rep replayReport, err error) {
	for {
		offset := s.archiveEnd
		line, err := r.ReadString('\n')
		s.archiveEnd += int64(len(line))
		if err == io.EOF {
			if line != "" {
				rep.incompleteTail, s.needsRepair = true, true
				// A full JSON object without its newline is also uncommitted.
				// Invalidate it before adding a newline so an interruption
				// between the separator and marker cannot promote it.
				s.tailSeparator = "!\n"
				if strings.HasSuffix(line, "!") {
					s.tailSeparator = "\n" // an earlier attempt was interrupted
				}
			}
			return rep, nil
		}
		if err != nil {
			return rep, err
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !s.replayRecord([]byte(line), offset, &rep) {
			rep.badLines++
			s.needsRepair = true
		}
	}
}

func (s *Session) replayRecord(line []byte, offset int64, rep *replayReport) bool {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &head) != nil {
		return false
	}
	switch head.Type {
	case "env":
		var ej envJSON
		if json.Unmarshal(line, &ej) != nil || ej.Message.Role == "" {
			return false
		}
		s.replayMessages([]llm.Message{fromMsgJSON(ej.Message)}, rep)
	case "first_prompt":
		var p firstPromptJSON
		if json.Unmarshal(line, &p) != nil || !s.canRecordFirstPrompt(p.User) {
			return false
		}
		s.firstPrompt = p.User
		s.replayMessages(legacyMessages(p.User, nil), rep)
	case "turn":
		var tj turnJSON
		if json.Unmarshal(line, &tj) != nil {
			return false
		}
		var msgs []llm.Message
		for _, m := range tj.Messages {
			msgs = append(msgs, fromMsgJSON(m))
		}
		if len(msgs) == 0 {
			var blocks []llm.Block
			for _, b := range tj.Blocks {
				blocks = append(blocks, fromBlockJSON(b))
			}
			msgs = legacyMessages(tj.User, blocks)
		}
		remainder, merged := s.turnRemainder(msgs, tj.CompletesFirstPrompt)
		if tj.CompletesFirstPrompt && !merged {
			rep.firstPromptMergeFailed, s.needsRepair = true, true
		}
		s.archivedTurns++
		s.replayMessages(remainder, rep)
		s.rememberDecisions(tj.L1Decisions)
	case "compact":
		var cj compactJSON
		if json.Unmarshal(line, &cj) != nil {
			return false
		}
		c := Compact{Trigger: cj.Trigger, Summary: cj.Summary, Before: cj.Before, After: cj.After, KeptFrom: cj.KeptFrom}
		c.TS, _ = time.Parse(time.RFC3339, cj.TS)
		for _, m := range cj.Messages {
			c.Messages = append(c.Messages, fromMsgJSON(m))
		}
		s.rememberCompact(c)
	case "rename":
		var rj renameJSON
		if json.Unmarshal(line, &rj) != nil || rj.Title == "" {
			return false
		}
		s.customTitle = rj.Title
	case "worktree":
		var wj worktreeJSON
		if json.Unmarshal(line, &wj) != nil {
			return false
		}
		switch wj.Action {
		case "enter":
			if strings.TrimSpace(wj.Name) == "" {
				return false
			}
			ts, _ := time.Parse(time.RFC3339, wj.TS)
			s.activeWorktree = &WorktreeState{
				Name:           wj.Name,
				Branch:         wj.Branch,
				Path:           wj.Path,
				OriginalBranch: wj.OriginalBranch,
				BaseCommit:     wj.BaseCommit,
			}
			s.activeWorktreeTS = ts
		case "exit":
			s.activeWorktree = nil
			s.activeWorktreeTS = time.Time{}
		default:
			return false
		}
	case "repair":
		var mark repairJSON
		if json.Unmarshal(line, &mark) != nil || !s.needsRepair || mark.Version != 1 || mark.ID != s.ID ||
			mark.Offset != offset || mark.RawLen == nil || *mark.RawLen != len(s.History) ||
			mark.PlayableLen == nil || *mark.PlayableLen != s.playableLen() {
			return false
		}
		s.needsRepair, s.blocked = false, false
	default:
		return false // includes unexpected meta records in the body
	}
	return true
}

func legacyMessages(user string, blocks []llm.Block) []llm.Message {
	msgs := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: user}}}}
	if len(blocks) > 0 {
		msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, Blocks: blocks})
	}
	return msgs
}

func (s *Session) replayMessages(msgs []llm.Message, rep *replayReport) {
	if reason := s.addMessages(msgs); reason != "" && rep.truncateReason == "" {
		rep.truncateReason = reason
	}
}

func (s *Session) addMessages(msgs []llm.Message) string {
	start := len(s.History)
	s.History = append(s.History, msgs...)
	reason := danglingToolBlock(msgs)
	if reason != "" {
		if s.playable == nil {
			s.playable = make([]int, start)
			for i := range s.playable {
				s.playable[i] = i
			}
		}
		s.blocked, s.needsRepair = true, true
		s.compactionStart = len(s.compactions)
	}
	if !s.blocked && s.playable != nil {
		for i := start; i < len(s.History); i++ {
			s.playable = append(s.playable, i)
		}
	}
	return reason
}

func (s *Session) playableLen() int {
	if s.playable == nil {
		return len(s.History)
	}
	return len(s.playable)
}

func (s *Session) playableIndex(i int) int {
	if s.playable == nil {
		return i
	}
	return s.playable[i]
}

// Verify L1 keys at the record's own baseline, before future turns can supply
// unrelated tool results at those positions.
func (s *Session) rememberDecisions(ds []compact.L1Decision) {
	if s.needsRepair {
		return
	}
	for _, d := range ds {
		key, ok := strings.CutPrefix(d.Key, "v1:")
		if !ok || d.Skip == (len(d.Preview) > 0) {
			continue
		}
		msg, block, _ := strings.Cut(key, ":")
		i, err := strconv.Atoi(msg)
		if err != nil || i < 0 || i >= s.playableLen() {
			continue
		}
		blocks := s.History[s.playableIndex(i)].Blocks
		j, err := strconv.Atoi(block)
		if err == nil && j >= 0 && j < len(blocks) && blocks[j].Kind == llm.BlockToolResult {
			s.decisions = append(s.decisions, d)
		}
	}
}

func (s *Session) rememberCompact(c Compact) {
	n := s.playableLen()
	c.unverified = s.needsRepair || c.KeptFrom < 0 || c.KeptFrom > n
	if !c.unverified {
		c.dividerAt = len(s.History)
		if c.KeptFrom < n {
			c.dividerAt = s.playableIndex(c.KeptFrom)
		}
	}
	s.compactions = append(s.compactions, c)
}

// Each assistant tool batch must be followed by its user result message, with
// exactly one result for each call. IDs can be reused by later batches.
func danglingToolBlock(msgs []llm.Message) string {
	var pending map[string]string
	for _, m := range msgs {
		if len(pending) > 0 && m.Role != llm.RoleUser {
			return "工具调用没有紧随其后的结果"
		}
		var next map[string]string
		for _, b := range m.Blocks {
			switch b.Kind {
			case llm.BlockToolUse:
				if m.Role != llm.RoleAssistant || b.ToolUse == nil || b.ToolUse.ID == "" {
					return "无效的工具调用"
				}
				if next == nil {
					next = make(map[string]string)
				}
				if _, duplicate := next[b.ToolUse.ID]; duplicate {
					return "同一批次的工具调用 ID 重复"
				}
				next[b.ToolUse.ID] = b.ToolUse.Name
			case llm.BlockToolResult:
				if m.Role != llm.RoleUser || b.ToolResult == nil {
					return "无效的工具结果"
				}
				id := b.ToolResult.ToolID
				name, ok := pending[id]
				if !ok || (name != "" && b.ToolResult.Name != "" && name != b.ToolResult.Name) {
					return "工具结果没有对应的调用"
				}
				delete(pending, id)
			}
		}
		if len(pending) > 0 {
			return "工具调用没有紧随其后的结果"
		}
		pending = next
	}
	if len(pending) > 0 {
		return "工具调用没有结果"
	}
	return ""
}
