// index.go 会话索引:每个会话一个小型 meta sidecar(JSON),供列表展示不必扫描 JSONL 正文。
// meta 是派生数据,可随时从 JSONL 重建;缺失或过期时按需补建,列表先用本地回退信息。
// 后台语义摘要由上层(cmd)生成后经 UpdateSummary 写入;本地标题取首条用户消息。
package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"eicode/internal/filelock"
)

const (
	metaName          = ".meta.json"
	metaLockName      = ".meta.lock"
	metaLockWait      = time.Second
	indexPreviewLimit = 256 << 10
)

// TitleSource 标题来源。
const (
	TitleFirstInput = "first_input" // 本地:首条用户消息
	TitleGenerated  = "generated"   // 后台模型生成
	TitleCustom     = "custom"      // 用户 /rename
)

// SessionMeta sidecar 内容。
type SessionMeta struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	TitleSource    string    `json:"title_source"`
	Summary        string    `json:"summary,omitempty"`
	MessageCount   int       `json:"message_count"`
	TurnCount      int       `json:"turn_count,omitempty"`
	HasFirstPrompt bool      `json:"has_first_prompt,omitempty"`
	ArchiveSize    int64     `json:"archive_size,omitempty"`
	ArchiveMtime   time.Time `json:"archive_mtime,omitzero"`
	CreatedAt      time.Time `json:"created_at"`
	LastActiveAt   time.Time `json:"last_active_at"`
	Archive        string    `json:"archive"` // JSONL 绝对路径
	Cwd            string    `json:"cwd,omitempty"`
	Provider       string    `json:"provider,omitempty"`
	Model          string    `json:"model,omitempty"`
	// SummaryTurns counts the archived turn records when the request began.
	SummaryTurns int `json:"summary_turns,omitempty"`
}

// ListItem 列表展示用的一行。
type ListItem struct {
	ID           string
	Title        string
	Summary      string
	MessageCount int
	LastActiveAt time.Time
	CreatedAt    time.Time
	Archive      string
	Cwd          string
	Provider     string
	Model        string
	HasMeta      bool // false = 从 JSONL 回退读取
}

// metaPath 会话 JSONL 对应的 sidecar 路径。
func metaPath(archive string) string {
	return strings.TrimSuffix(archive, ".jsonl") + metaName
}

// writeMeta 原子写 sidecar。
func writeMeta(archive string, m SessionMeta) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(metaPath(archive), raw, 0o600)
}

// readMeta 读 sidecar;不存在或损坏返回 nil。
func readMeta(archive string) *SessionMeta {
	raw, err := os.ReadFile(metaPath(archive))
	if err != nil {
		return nil
	}
	var m SessionMeta
	if json.Unmarshal(raw, &m) != nil || m.ID == "" {
		return nil
	}
	return &m
}

// atomicWriteFile 先写临时文件再 rename。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func withMetaLock(archive string, update func(*os.Root) error) error {
	dir, err := os.OpenRoot(filepath.Dir(archive))
	if err != nil {
		return err
	}
	defer dir.Close()
	ctx, cancel := context.WithTimeout(context.Background(), metaLockWait)
	defer cancel()
	lock, err := filelock.Open(ctx, dir, metaLockName)
	if err != nil {
		return fmt.Errorf("获取会话元数据锁: %w", err)
	}
	defer lock.Close()
	return update(dir)
}

// writeMetaLocked is called with the session mutex and archive writer lock held.
func (s *Session) writeMetaLocked() error {
	return withMetaLock(s.path, func(_ *os.Root) error {
		info, err := s.file.Stat()
		if err != nil {
			return err
		}
		if info.Size() != s.archiveEnd {
			return errors.New("会话文件已在外部改变")
		}
		m := readMeta(s.path)
		if m == nil || m.ID != s.ID || m.Cwd != s.archiveCwd {
			m = &SessionMeta{ID: s.ID, CreatedAt: s.StartedAt, TitleSource: TitleFirstInput}
		}
		m.ID, m.Archive, m.Cwd, m.Provider, m.Model = s.ID, s.path, s.archiveCwd, s.Provider, s.Model
		m.MessageCount, m.TurnCount = len(s.History), s.archivedTurns
		m.HasFirstPrompt = s.firstPrompt != ""
		m.ArchiveSize, m.ArchiveMtime = info.Size(), info.ModTime()
		m.LastActiveAt = time.Now()
		if s.customTitle != "" {
			m.Title, m.TitleSource = s.customTitle, TitleCustom
		} else if m.TitleSource != TitleCustom && m.TitleSource != TitleGenerated {
			if t := s.firstUserText(); t != "" {
				m.Title, m.TitleSource = titleOf(t), TitleFirstInput
			}
		}
		return writeMeta(s.path, *m)
	})
}

// firstUserText 首条真实用户输入(跳过 env/reminder/context)。
func (s *Session) firstUserText() string {
	for _, msg := range s.History {
		if msg.Role == "user" && msg.Origin == "" {
			if text := msg.Text(); text != "" {
				return text
			}
		}
	}
	return ""
}

// titleOf 取首行、压缩空白、截到 60 个 rune。
func titleOf(t string) string {
	t = strings.TrimSpace(t)
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[:i]
	}
	t = strings.Join(strings.Fields(t), " ")
	r := []rune(t)
	if len(r) > 60 {
		t = string(r[:60]) + "…"
	}
	return t
}

// UpdateSummary merges a background result into the current sidecar.
func UpdateSummary(archive, title, summary string, turns int) error {
	original, err := os.Lstat(archive)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !original.Mode().IsRegular() {
		return nil
	}
	return withMetaLock(archive, func(dir *os.Root) error {
		current, err := dir.Lstat(filepath.Base(archive))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !os.SameFile(original, current) {
			return nil
		}
		m := readMeta(archive)
		if m == nil || turns <= m.SummaryTurns {
			return nil
		}
		if m.TitleSource != TitleCustom && title != "" {
			m.Title, m.TitleSource = title, TitleGenerated
		}
		m.Summary, m.SummaryTurns = summary, turns
		return writeMeta(archive, *m)
	})
}

// Rename stages the title on a draft; an archived session appends a rename record.
func (s *Session) Rename(title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	title = strings.TrimSpace(title)
	if title == "" {
		return nil
	}
	s.customTitle = title
	if s.file == nil {
		return s.writeErr
	}
	line, err := encodeRename(title)
	if err != nil {
		return err
	}
	if err := s.appendRecords(append(append(s.beginAppend(), line...), '\n')); err != nil {
		return err
	}
	return s.writeMetaLocked()
}

func encodeRename(title string) ([]byte, error) {
	return json.Marshal(renameJSON{Type: "rename", TS: time.Now().Format(time.RFC3339), Title: title})
}

type renameJSON struct {
	Type  string `json:"type"`
	TS    string `json:"ts"`
	Title string `json:"title"`
}

// List returns the project's verified archives, excluding confirmed empty ones.
// A healthy index supplies the presentation fields without reading turn records.
func List(cwd string) ([]ListItem, error) {
	root, err := Root()
	if err != nil {
		return nil, err
	}
	candidates, err := archives(root, cwd)
	if err != nil {
		return nil, err
	}
	var items []ListItem
	for _, a := range candidates {
		if item, empty := loadItem(a); !empty {
			items = append(items, item)
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].LastActiveAt.After(items[j].LastActiveAt) })
	return items, nil
}

// loadItem reports whether the archive is known to have no saved conversation.
func loadItem(a archiveCandidate) (ListItem, bool) {
	m := a.header
	it := ListItem{Archive: a.path, ID: m.ID, Cwd: m.Cwd, Provider: m.Provider, Model: m.Model, LastActiveAt: a.info.ModTime()}
	it.CreatedAt, _ = time.Parse(time.RFC3339, m.StartedAt)
	var cachedRename string
	var indexedSize int64
	if side := readMeta(a.path); side != nil && side.ID == m.ID && side.Cwd == m.Cwd {
		if side.TitleSource == TitleCustom {
			cachedRename, indexedSize = side.Title, side.ArchiveSize
		}
		exact := side.ArchiveSize == a.info.Size() && side.ArchiveMtime.Equal(a.info.ModTime())
		legacy := side.ArchiveSize == 0 && side.ArchiveMtime.IsZero()
		// Old sidecars can still supply presentation data, but not prove a saved record exists.
		if exact || legacy {
			it.Title, it.Summary, it.MessageCount, it.HasMeta = side.Title, side.Summary, side.MessageCount, true
			if side.LastActiveAt.After(it.LastActiveAt) {
				it.LastActiveAt = side.LastActiveAt
			}
		}
		if exact && (side.TurnCount > 0 || side.HasFirstPrompt) && it.Title != "" {
			return it, false
		}
	}
	preview := lightRead(a)
	renameAfterIndex := indexedSize > 0 && preview.renameOffset >= indexedSize
	switch {
	case preview.renamed != "" && (preview.complete || cachedRename == "" || renameAfterIndex):
		it.Title = preview.renamed
	case !preview.complete && cachedRename != "":
		it.Title = cachedRename
	case it.Title == "":
		it.Title = titleOf(preview.first)
	}
	it.MessageCount = max(it.MessageCount, preview.count)
	return it, preview.empty
}

type archivePreview struct {
	first, renamed  string
	renameOffset    int64
	count           int
	complete, empty bool
}

// lightRead scans committed records up to the preview limit. Only actual EOF
// confirms the scan is complete or that an archive has no saved conversation.
func lightRead(a archiveCandidate) (p archivePreview) {
	f, err := os.Open(a.path)
	if err != nil {
		return
	}
	defer f.Close()
	limit := &io.LimitedReader{R: f, N: indexPreviewLimit}
	r := bufio.NewReaderSize(limit, archiveHeaderLimit)
	m, headerLen, err := readArchiveHeader(r)
	if err != nil || m != a.header {
		return
	}
	offset := int64(headerLen)
	var saved, pending bool
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			if err == io.EOF && limit.N == 0 {
				// Probe past the limit without scanning any more records.
				var next [1]byte
				_, err = f.Read(next[:])
			}
			p.complete = err == io.EOF
			p.empty = p.complete && !saved
			return
		}
		start := offset
		offset += int64(len(line))
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &head) != nil {
			continue
		}
		switch head.Type {
		case "rename":
			var rec renameJSON
			if json.Unmarshal(line, &rec) == nil && rec.Title != "" {
				p.renamed, p.renameOffset = rec.Title, start
			}
		case "first_prompt":
			var rec firstPromptJSON
			if !saved && json.Unmarshal(line, &rec) == nil && strings.TrimSpace(rec.User) != "" {
				p.first, saved, pending = rec.User, true, true
				p.count++
			}
		case "turn":
			var rec turnJSON
			if json.Unmarshal(line, &rec) != nil {
				continue
			}
			saved = true
			if pending {
				if completesIndexedPrompt(rec, p.first) {
					p.count--
				}
				pending = false
			}
			if len(rec.Messages) == 0 {
				p.count++
				if len(rec.Blocks) > 0 {
					p.count++
				}
			} else {
				p.count += len(rec.Messages)
			}
			if p.first == "" {
				p.first = turnUserText(rec)
			}
		}
	}
}

func completesIndexedPrompt(t turnJSON, first string) bool {
	if !t.CompletesFirstPrompt {
		return false
	}
	if len(t.Messages) == 0 {
		return t.User == first
	}
	return matchesFirstPrompt(fromMsgJSON(t.Messages[0]), first)
}

func turnUserText(t turnJSON) string {
	if len(t.Messages) == 0 {
		return t.User
	}
	for _, m := range t.Messages {
		if m.Role != "user" || m.Origin != "" {
			continue
		}
		var text strings.Builder
		for _, b := range m.Blocks {
			if b.Kind == "text" {
				text.WriteString(b.Text)
			}
		}
		if text.Len() > 0 {
			return text.String()
		}
	}
	return ""
}
