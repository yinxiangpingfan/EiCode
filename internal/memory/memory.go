// Package memory 实现 EiCode 的自动记忆:按作用域(用户级 / 项目级)存放可独立编辑的
// Markdown 笔记,派生 MEMORY.md 索引注入模型请求,并给提取器提供带版本校验的原子写入。
// 契约与不变式的权威定义见 task-spec task-auto-memory(落地后迁入本目录 SPEC.md)。
//
//	~/.eicode/memory/                      用户级:user、feedback
//	  MEMORY.md                            派生索引:每行一条(name、描述、相对路径)
//	  <name>.md                            frontmatter{name,description,type} + 正文
//	<工作树根>/.eicode/memory/             项目级:project、reference(项目可提交或忽略)
//	~/.eicode/memory.yaml                  开关 {enabled}(默认开启)
package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Scope 记忆作用域。
type Scope string

const (
	ScopeUser    Scope = "user"
	ScopeProject Scope = "project"
)

// Type 四类记忆;type 决定落盘作用域(user/feedback → 用户级;project/reference → 项目级)。
type Type string

const (
	TypeUser      Type = "user"
	TypeFeedback  Type = "feedback"
	TypeProject   Type = "project"
	TypeReference Type = "reference"
)

// ScopeFor 返回 type 所属作用域;未知 type 返回 false。
func ScopeFor(t Type) (Scope, bool) {
	switch t {
	case TypeUser, TypeFeedback:
		return ScopeUser, true
	case TypeProject, TypeReference:
		return ScopeProject, true
	}
	return "", false
}

// 注入预算:两个作用域的索引合计(任一先达到即停止,只在完整条目边界截断)。
const (
	MaxIndexLines = 200
	MaxIndexBytes = 25 * 1024
	// MaxNoteBytes 单条笔记正文上限(提取器超限不写)。
	MaxNoteBytes = 8 * 1024
)

const (
	IndexName    = "MEMORY.md"
	settingsName = "memory.yaml"
)

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ErrDisabled 记忆已关闭。
var ErrDisabled = errors.New("自动记忆已关闭")

// ErrStale 底稿在提取期间被改动(用户手改/清空/并行写入),本次结果作废。
var ErrStale = errors.New("记忆文件在提取期间已变更")

// Note 一条记忆:frontmatter 元数据 + 正文。
type Note struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Type        Type   `yaml:"type"`
	Body        string `yaml:"-"`

	Scope Scope  `yaml:"-"`
	Path  string `yaml:"-"` // 磁盘路径(用户定位编辑)
}

// Note 在磁盘上的 frontmatter 形态。
type noteFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Type        Type   `yaml:"type"`
}

// IndexEntry 索引里的一行。
type IndexEntry struct {
	Name        string
	Description string
	File        string // 相对作用域目录
	Type        Type
}

// Settings 开关文件 ~/.eicode/memory.yaml。
type Settings struct {
	Enabled *bool `yaml:"enabled"` // nil = 默认开启
}

// IsEnabled 缺省开启。
func (s Settings) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// Change 一次提取的结构化变更提案(由程序校验后落盘)。
type Change struct {
	Op          string // add | update | delete
	Type        Type   // add/update 必填
	Name        string // add/update/delete 必填,小写短横线
	Description string // add/update 必填
	Body        string // add/update 必填
	Reason      string // delete 的失效依据
}

// Valid 校验一条变更的字段;返回用户可读的原因,空串 = 合法。
func (c Change) Valid() string {
	switch c.Op {
	case "add", "update":
		if _, ok := ScopeFor(c.Type); !ok {
			return fmt.Sprintf("type %q 不合法", c.Type)
		}
		if !nameRe.MatchString(c.Name) {
			return fmt.Sprintf("name %q 不合法(小写字母数字与短横线,≤64)", c.Name)
		}
		if strings.TrimSpace(c.Description) == "" {
			return "description 为空"
		}
		if strings.TrimSpace(c.Body) == "" {
			return "body 为空"
		}
		if len(c.Body) > MaxNoteBytes {
			return fmt.Sprintf("body 超过 %d 字节", MaxNoteBytes)
		}
	case "delete":
		if !nameRe.MatchString(c.Name) {
			return fmt.Sprintf("name %q 不合法", c.Name)
		}
		if strings.TrimSpace(c.Reason) == "" {
			return "delete 必须给出失效依据"
		}
	default:
		return fmt.Sprintf("op %q 不合法", c.Op)
	}
	return ""
}

// Store 两个作用域的记忆目录 + 开关 + 版本计数。
type Store struct {
	mu       sync.RWMutex
	userDir  string // ~/.eicode
	projDir  string // 工作树根(空 = 无项目级)
	versions map[Scope]uint64
}

// New 构造记忆仓库。userDir 为 ~/.eicode;projDir 为工作树根(空串 = 不启用项目级)。
func New(userDir, projDir string) *Store {
	return &Store{userDir: userDir, projDir: projDir, versions: map[Scope]uint64{ScopeUser: 1, ScopeProject: 1}}
}

// Dir 返回作用域目录(不保证存在)。
func (s *Store) Dir(sc Scope) string {
	switch sc {
	case ScopeUser:
		return filepath.Join(s.userDir, "memory")
	case ScopeProject:
		if s.projDir == "" {
			return ""
		}
		return filepath.Join(s.projDir, ".eicode", "memory")
	}
	return ""
}

// SettingsPath 开关文件路径。
func (s *Store) SettingsPath() string { return filepath.Join(s.userDir, settingsName) }

// Enabled 读取开关;文件缺失或不可读按默认开启。
func (s *Store) Enabled() bool {
	raw, err := os.ReadFile(s.SettingsPath())
	if err != nil {
		return true
	}
	var st Settings
	if yaml.Unmarshal(raw, &st) != nil {
		return true
	}
	return st.IsEnabled()
}

// SetEnabled 写开关(原子替换);同时递增版本,让在途提取作废。
func (s *Store) SetEnabled(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := yaml.Marshal(Settings{Enabled: &on})
	if err != nil {
		return err
	}
	if err := atomicWrite(s.SettingsPath(), raw, 0o644); err != nil {
		return err
	}
	s.bump(ScopeUser)
	s.bump(ScopeProject)
	return nil
}

// Version 当前版本(提取前快照,提交时比对)。
func (s *Store) Version(sc Scope) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.versions[sc]
}

func (s *Store) bump(sc Scope) { s.versions[sc]++ }

// Notes 列出作用域下的全部笔记(按 name 排序);坏文件跳过并计入 problems。
func (s *Store) Notes(sc Scope) ([]Note, []string) {
	dir := s.Dir(sc)
	if dir == "" {
		return nil, nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	var notes []Note
	var problems []string
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || e.Name() == IndexName {
			continue
		}
		p := filepath.Join(dir, e.Name())
		n, err := ReadNote(p)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", e.Name(), err))
			continue
		}
		n.Scope, n.Path = sc, p
		notes = append(notes, n)
	}
	sort.Slice(notes, func(i, j int) bool { return notes[i].Name < notes[j].Name })
	return notes, problems
}

// ReadNote 读取并解析一个笔记文件。
func ReadNote(path string) (Note, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Note{}, err
	}
	return parseNote(raw)
}

// parseNote 解析 frontmatter + 正文。
func parseNote(raw []byte) (Note, error) {
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	if !strings.HasPrefix(text, "---\n") {
		return Note{}, fmt.Errorf("缺少 frontmatter")
	}
	rest := text[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return Note{}, fmt.Errorf("frontmatter 未闭合")
	}
	var fm noteFrontmatter
	if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err != nil {
		return Note{}, fmt.Errorf("frontmatter 解析失败: %w", err)
	}
	if _, ok := ScopeFor(fm.Type); !ok {
		return Note{}, fmt.Errorf("type %q 不合法", fm.Type)
	}
	if !nameRe.MatchString(fm.Name) {
		return Note{}, fmt.Errorf("name %q 不合法", fm.Name)
	}
	body := strings.TrimSpace(rest[end+4:])
	return Note{Name: fm.Name, Description: fm.Description, Type: fm.Type, Body: body}, nil
}

// Render 渲染为磁盘文件内容。
func (n Note) Render() []byte {
	fm, _ := yaml.Marshal(noteFrontmatter{Name: n.Name, Description: n.Description, Type: n.Type})
	var sb strings.Builder
	sb.WriteString("---\n")
	sb.Write(fm)
	sb.WriteString("---\n\n")
	sb.WriteString(strings.TrimSpace(n.Body))
	sb.WriteString("\n")
	return []byte(sb.String())
}

// Index 渲染作用域索引(每行 "- [name](file) — description"),受预算约束;
// 返回正文、省略条数。
func Index(notes []Note, lineBudget, byteBudget int) (string, int) {
	var sb strings.Builder
	used, lines := 0, 0
	for i, n := range notes {
		line := fmt.Sprintf("- [%s](%s.md) — %s", n.Name, n.Name, strings.ReplaceAll(n.Description, "\n", " "))
		cost := len(line) + 1
		if lines >= lineBudget || used+cost > byteBudget {
			return sb.String(), len(notes) - i
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
		used += cost
		lines++
	}
	return sb.String(), 0
}

// CombinedIndex 按项目级在前、用户级在后排布,两级合计受同一预算(行数与字节任一先到即停);
// 返回项目级正文、用户级正文与省略条数。
func CombinedIndex(project, user []Note, lineBudget, byteBudget int) (string, string, int) {
	var all []Note
	all = append(all, project...)
	all = append(all, user...)
	body, omitted := Index(all, lineBudget, byteBudget)
	// 按来源切回两段:索引行顺序与 all 一致,数行即可。
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(body) == 0 {
		lines = nil
	}
	n := len(lines)
	if n > len(project) {
		n = len(project)
	}
	return joinLines(lines[:n]), joinLines(lines[n:]), omitted
}

func joinLines(ls []string) string {
	if len(ls) == 0 {
		return ""
	}
	return strings.Join(ls, "\n") + "\n"
}

// WriteIndexFromNotes 把索引写入作用域目录(派生文件,可随时重建)。
func (s *Store) WriteIndexFromNotes(sc Scope, notes []Note) error {
	dir := s.Dir(sc)
	if dir == "" {
		return nil
	}
	body, _ := Index(notes, 1<<30, 1<<30) // 磁盘索引不受注入预算限制
	return atomicWrite(filepath.Join(dir, IndexName), []byte(body), 0o644)
}

// RebuildIndex 扫描目录重建索引。
func (s *Store) RebuildIndex(sc Scope) error {
	notes, _ := s.Notes(sc)
	return s.WriteIndexFromNotes(sc, notes)
}

// Clear 清空作用域:删除全部笔记与索引,递增版本。
func (s *Store) Clear(sc Scope) error {
	dir := s.Dir(sc)
	if dir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ents, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	s.bump(sc)
	return nil
}

// Apply 校验并原子落盘一组变更。expected 是提取前快照的版本;不一致返回 ErrStale。
// 返回实际写入的条数与按条跳过的原因。
func (s *Store) Apply(expected map[Scope]uint64, changes []Change) (applied int, skipped []string, err error) {
	// 先整体校验。
	for _, c := range changes {
		if why := c.Valid(); why != "" {
			return 0, []string{fmt.Sprintf("%s %s: %s", c.Op, c.Name, why)}, nil
		}
	}
	// 锁定涉及的 scope 并比对版本。
	touched := map[Scope]bool{}
	for _, c := range changes {
		sc, _ := ScopeFor(c.Type)
		if c.Op == "delete" && sc == "" {
			// delete 没带 type:在两个作用域里查找
			touched[ScopeUser], touched[ScopeProject] = true, true
			continue
		}
		touched[sc] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for sc := range touched {
		if sc == ScopeProject && s.projDir == "" {
			continue
		}
		if expected[sc] != s.versions[sc] {
			return 0, nil, ErrStale
		}
	}
	// 逐条应用;单条 IO 失败不回滚已写入条目(每条独立原子)。
	for _, c := range changes {
		sc, ok := ScopeFor(c.Type)
		if c.Op == "delete" && !ok {
			sc = s.locate(c.Name)
		}
		if sc == "" || s.Dir(sc) == "" {
			skipped = append(skipped, fmt.Sprintf("delete %s: 未找到", c.Name))
			continue
		}
		dir := s.Dir(sc)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return applied, skipped, err
		}
		path := filepath.Join(dir, c.Name+".md")
		switch c.Op {
		case "add":
			if _, err := os.Stat(path); err == nil {
				skipped = append(skipped, fmt.Sprintf("add %s: 已存在", c.Name))
				continue
			}
			n := Note{Name: c.Name, Description: c.Description, Type: c.Type, Body: c.Body}
			if err := atomicWrite(path, n.Render(), 0o644); err != nil {
				return applied, skipped, err
			}
			applied++
		case "update":
			if _, err := os.Stat(path); err != nil {
				skipped = append(skipped, fmt.Sprintf("update %s: 不存在", c.Name))
				continue
			}
			n := Note{Name: c.Name, Description: c.Description, Type: c.Type, Body: c.Body}
			if err := atomicWrite(path, n.Render(), 0o644); err != nil {
				return applied, skipped, err
			}
			applied++
		case "delete":
			if err := os.Remove(path); err != nil {
				skipped = append(skipped, fmt.Sprintf("delete %s: %v", c.Name, err))
				continue
			}
			applied++
		}
	}
	for sc := range touched {
		if s.Dir(sc) != "" {
			_ = s.RebuildIndexLocked(sc)
			s.bump(sc)
		}
	}
	return applied, skipped, nil
}

// locate 按 name 找笔记所在作用域。
func (s *Store) locate(name string) Scope {
	for _, sc := range []Scope{ScopeUser, ScopeProject} {
		dir := s.Dir(sc)
		if dir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, name+".md")); err == nil {
			return sc
		}
	}
	return ""
}

// RebuildIndexLocked 需持有写锁。
func (s *Store) RebuildIndexLocked(sc Scope) error {
	notes, _ := s.Notes(sc)
	return s.WriteIndexFromNotes(sc, notes)
}

// ReadByName 按需读取:只允许当前作用域索引指向的具体条目,不允许任意路径。
func (s *Store) ReadByName(sc Scope, name string) (Note, error) {
	if !nameRe.MatchString(name) {
		return Note{}, fmt.Errorf("name 不合法")
	}
	dir := s.Dir(sc)
	if dir == "" {
		return Note{}, fmt.Errorf("作用域不可用")
	}
	return ReadNote(filepath.Join(dir, name+".md"))
}

// ParseChanges 解析提取器返回的 JSON 变更列表。
func ParseChanges(raw string) ([]Change, error) {
	raw = strings.TrimSpace(raw)
	// 容忍 ```json 围栏。
	if strings.HasPrefix(raw, "```") {
		if i := strings.Index(raw[3:], "```"); i >= 0 {
			inner := raw[3 : 3+i]
			inner = strings.TrimPrefix(inner, "json")
			raw = strings.TrimSpace(inner)
		}
	}
	if raw == "" || raw == "[]" || raw == "null" {
		return nil, nil
	}
	var cs []Change
	if err := json.Unmarshal([]byte(raw), &cs); err != nil {
		return nil, fmt.Errorf("变更不是合法 JSON 数组: %w", err)
	}
	return cs, nil
}

// atomicWrite 先写临时文件再 rename。
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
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

// Now 便于测试替换时间。
var Now = time.Now
