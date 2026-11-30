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
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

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

var errReset = fmt.Errorf("%w: 记忆已清空或开关已变更", ErrStale)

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
	Enabled  *bool  `yaml:"enabled"` // nil = 默认开启
	Revision uint64 `yaml:"revision,omitempty"`
}

// IsEnabled 缺省开启。
func (s Settings) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// Change 一次提取的结构化变更提案(由程序校验后落盘)。
type Change struct {
	Op          string // add | update | delete
	Type        Type   // add/update/delete 必填
	Name        string // add/update/delete 必填,小写短横线
	Description string // add/update 必填
	Body        string // add/update 必填
	Reason      string // delete 的失效依据
}

// Valid 校验一条变更的字段;返回用户可读的原因,空串 = 合法。
func (c Change) Valid() string {
	switch c.Op {
	case "add", "update", "delete":
	default:
		return fmt.Sprintf("op %q 不合法", c.Op)
	}
	if _, ok := ScopeFor(c.Type); !ok {
		return fmt.Sprintf("type %q 不合法", c.Type)
	}
	if !nameRe.MatchString(c.Name) {
		return fmt.Sprintf("name %q 不合法(小写字母数字与短横线,≤64)", c.Name)
	}
	if c.Op == "delete" {
		if strings.TrimSpace(c.Reason) == "" {
			return "delete 必须给出失效依据"
		}
		return ""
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
	return ""
}

// Store owns the user and project memory directories. Project access is authorized by the caller.
type Store struct {
	mu      sync.RWMutex
	userDir string
	projDir string
}

// New 构造记忆仓库。userDir 为 ~/.eicode;projDir 为工作树根(空串 = 不启用项目级)。
func New(userDir, projDir string) *Store {
	return &Store{userDir: userDir, projDir: projDir}
}

// Dir 返回作用域目录(不保证存在)。
func (s *Store) Dir(sc Scope) string {
	switch sc {
	case ScopeUser:
		if s.userDir == "" {
			return ""
		}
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
func (s *Store) SettingsPath() string {
	if s.userDir == "" {
		return ""
	}
	return filepath.Join(s.userDir, settingsName)
}

// Enabled 读取开关;文件缺失或不可读按默认开启。
func (s *Store) Enabled() bool {
	root, err := openBaseDir(s.userDir, false)
	if err != nil {
		return true
	}
	defer root.Close()
	settings, err := loadSettings(root)
	return err != nil || settings.IsEnabled()
}

// SetEnabled saves the switch and its revision in one atomic replacement.
func (s *Store) SetEnabled(on bool) error {
	locks, err := s.lockScopes(context.Background(), false)
	if err != nil {
		return err
	}
	defer locks.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := loadSettings(locks.user)
	if err != nil {
		return err
	}
	if settings.Revision == ^uint64(0) {
		return fmt.Errorf("记忆开关版本已达上限")
	}
	raw, err := yaml.Marshal(Settings{Enabled: &on, Revision: settings.Revision + 1})
	if err != nil {
		return err
	}
	return atomicWrite(locks.user, settingsName, raw, false)
}

// Version returns a version suitable for Apply; zero indicates an unavailable snapshot.
func (s *Store) Version(sc Scope) uint64 {
	snapshot, err := s.snapshot(context.Background(), []Scope{sc}, false)
	if err != nil {
		return 0
	}
	return snapshot.versions[sc]
}

// Notes 列出作用域下的全部笔记(按 name 排序);坏文件跳过并计入 problems。
func (s *Store) Notes(sc Scope) ([]Note, []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Dir(sc) == "" {
		return nil, nil
	}
	root, err := s.openScope(sc, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []string{err.Error()}
	}
	defer root.Close()
	notes, problems, err := listNotes(root, sc)
	if err != nil {
		problems = append(problems, err.Error())
	}
	return notes, problems
}

func listNotes(root *os.Root, sc Scope) ([]Note, []string, error) {
	entries, err := fs.ReadDir(root.FS(), ".") // 按文件名排序
	if err != nil {
		return nil, nil, err
	}
	var notes []Note
	var problems []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || e.Name() == IndexName {
			continue
		}
		n, err := readScopedNote(root, sc, e.Name())
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", e.Name(), err))
			continue
		}
		notes = append(notes, n)
	}
	slices.SortFunc(notes, func(a, b Note) int { return strings.Compare(a.Name, b.Name) })
	return notes, problems, nil
}

func noteName(file string) (string, bool) {
	name, ok := strings.CutSuffix(file, ".md")
	return name, ok && nameRe.MatchString(name)
}

func readScopedNote(root *os.Root, sc Scope, file string) (Note, error) {
	if _, ok := noteName(file); !ok {
		return Note{}, fmt.Errorf("笔记文件名 %q 不合法", file)
	}
	raw, _, err := readRegular(root, file)
	if err != nil {
		return Note{}, err
	}
	return parseScopedNote(root, sc, file, raw)
}

func parseScopedNote(root *os.Root, sc Scope, file string, raw []byte) (Note, error) {
	name, _ := noteName(file)
	n, err := parseNote(raw)
	if err != nil {
		return Note{}, err
	}
	if n.Name != name {
		return Note{}, fmt.Errorf("name %q 与文件名 %q 不符", n.Name, file)
	}
	if scope, _ := ScopeFor(n.Type); scope != sc {
		return Note{}, fmt.Errorf("type %q 不属于 %s 作用域", n.Type, sc)
	}
	n.Scope, n.Path = sc, filepath.Join(root.Name(), file)
	return n, nil
}

// ReadNote 读取并解析调用方指定的文件。按作用域读取请使用 Store.ReadByName。
func ReadNote(path string) (Note, error) {
	root, err := openBaseDir(filepath.Dir(path), false)
	if err != nil {
		return Note{}, err
	}
	defer root.Close()
	raw, _, err := readRegular(root, filepath.Base(path))
	if err != nil {
		return Note{}, err
	}
	return parseNote(raw)
}

// parseNote 解析 frontmatter + 正文。
func parseNote(raw []byte) (Note, error) {
	text := strings.TrimPrefix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\uFEFF")
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return Note{}, fmt.Errorf("缺少 frontmatter")
	}
	front, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		front, ok = strings.CutSuffix(rest, "\n---")
		if !ok {
			return Note{}, fmt.Errorf("frontmatter 未闭合")
		}
	}
	var fm noteFrontmatter
	if err := yaml.Unmarshal([]byte(front), &fm); err != nil {
		return Note{}, fmt.Errorf("frontmatter 解析失败: %w", err)
	}
	if _, ok := ScopeFor(fm.Type); !ok {
		return Note{}, fmt.Errorf("type %q 不合法", fm.Type)
	}
	if !nameRe.MatchString(fm.Name) {
		return Note{}, fmt.Errorf("name %q 不合法", fm.Name)
	}
	return Note{Name: fm.Name, Description: fm.Description, Type: fm.Type, Body: strings.TrimSpace(body)}, nil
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

func writeIndex(root *os.Root, notes []Note) error {
	body, _ := Index(notes, 1<<30, 1<<30) // 磁盘索引不受注入预算限制
	return atomicWrite(root, IndexName, []byte(body), false)
}

// RebuildIndex regenerates the derived index under the scope's write lock.
func (s *Store) RebuildIndex(sc Scope) error {
	if s.Dir(sc) == "" {
		return nil
	}
	locks, err := s.lockScopes(context.Background(), sc == ScopeProject)
	if err != nil {
		return err
	}
	defer locks.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := openChildDir(locks.base(sc), "memory", true)
	if err != nil {
		return err
	}
	defer root.Close()
	return rebuildIndex(root, sc)
}

func rebuildIndex(root *os.Root, sc Scope) error {
	notes, _, err := listNotes(root, sc)
	if err != nil {
		return err
	}
	return writeIndex(root, notes)
}

// Clear removes the scope's notes and index and records a reset even for an empty scope.
func (s *Store) Clear(sc Scope) error {
	if s.Dir(sc) == "" {
		return nil
	}
	locks, err := s.lockScopes(context.Background(), sc == ScopeProject)
	if err != nil {
		return err
	}
	defer locks.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	base := locks.base(sc)
	revision, err := readRevision(base)
	if err != nil {
		return err
	}
	root, err := openChildDir(base, "memory", false)
	if errors.Is(err, os.ErrNotExist) {
		return advanceRevision(base, revision, true)
	}
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	if err := advanceRevision(base, revision, true); err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		if name == IndexName {
			info, err := root.Lstat(name)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
		} else if _, err := readScopedNote(root, sc, name); err != nil {
			continue
		}
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Apply 校验并原子落盘一组变更。expected 是每个允许写入作用域的提取前快照;缺失或不一致返回 ErrStale。
// 返回实际写入的条数与按条跳过的原因。
func (s *Store) Apply(expected map[Scope]uint64, changes []Change) (applied int, skipped []string, err error) {
	return s.apply(context.Background(), expected, changes, nil)
}

func (s *Store) apply(ctx context.Context, expected map[Scope]uint64, changes []Change, expectedReset *resetStamp) (applied int, skipped []string, err error) {
	// 先整体校验,禁止未指定 type 的变更跨作用域查找。
	touched := make(map[Scope]bool)
	for _, c := range changes {
		if why := c.Valid(); why != "" {
			return 0, []string{fmt.Sprintf("%s %s: %s", c.Op, c.Name, why)}, nil
		}
		sc, _ := ScopeFor(c.Type)
		touched[sc] = true
	}
	if len(touched) == 0 {
		return 0, nil, nil
	}
	for sc := range touched {
		if expected[sc] == 0 || s.Dir(sc) == "" {
			return 0, nil, ErrStale
		}
	}
	includeProject := touched[ScopeProject] || (expectedReset != nil && expected[ScopeProject] != 0)
	locks, err := s.lockScopes(ctx, includeProject)
	if err != nil {
		return 0, nil, err
	}
	defer locks.close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	settings, err := loadSettings(locks.user)
	if err != nil {
		return 0, nil, err
	}
	if !settings.IsEnabled() {
		return 0, nil, ErrDisabled
	}

	revisions, reset, err := locks.revisions(settings)
	if err != nil {
		return 0, nil, err
	}
	if expectedReset != nil && reset != *expectedReset {
		return 0, nil, errReset
	}
	roots := make(map[Scope]*os.Root)
	advanced := make(map[*os.Root]bool)
	modified := make(map[Scope]bool)
	defer func() {
		for sc, root := range roots {
			if modified[sc] {
				_ = rebuildIndex(root, sc) // derived from the notes successfully written
			}
			root.Close()
		}
	}()
	for sc := range touched {
		base := locks.base(sc)
		v, _, err := snapshotScope(ctx, sc, base, settings, revisions[sc], false)
		if err != nil {
			return 0, nil, err
		}
		if expected[sc] != v {
			return 0, nil, ErrStale
		}
	}

	for _, c := range changes {
		sc, _ := ScopeFor(c.Type)
		base := locks.base(sc)
		root := roots[sc]
		if root == nil {
			if err := ctx.Err(); err != nil {
				return applied, skipped, err
			}
			root, err = openChildDir(base, "memory", c.Op == "add")
			if errors.Is(err, os.ErrNotExist) && c.Op != "add" {
				skipped = append(skipped, fmt.Sprintf("%s %s: 不存在", c.Op, c.Name))
				continue
			}
			if err != nil {
				return applied, skipped, err
			}
			roots[sc] = root
		}
		file := c.Name + ".md"
		if c.Op == "add" {
			if _, err := root.Lstat(file); err == nil {
				skipped = append(skipped, fmt.Sprintf("add %s: 已存在", c.Name))
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return applied, skipped, err
			}
		} else {
			n, err := readExactNote(root, sc, file)
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("%s %s: %v", c.Op, c.Name, err))
				continue
			}
			if n.Type != c.Type {
				skipped = append(skipped, fmt.Sprintf("%s %s: type %q 与现有笔记的 %q 不符", c.Op, c.Name, c.Type, n.Type))
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			return applied, skipped, err
		}
		if !advanced[base] {
			if err := advanceRevision(base, revisions[sc], false); err != nil {
				return applied, skipped, err
			}
			advanced[base] = true
		}
		if err := ctx.Err(); err != nil {
			return applied, skipped, err
		}
		if c.Op == "delete" {
			if err := root.Remove(file); err != nil {
				skipped = append(skipped, fmt.Sprintf("delete %s: %v", c.Name, err))
				continue
			}
		} else {
			n := Note{Name: c.Name, Description: c.Description, Type: c.Type, Body: c.Body}
			if err := atomicWrite(root, file, n.Render(), c.Op == "add"); err != nil {
				if c.Op == "add" && errors.Is(err, os.ErrExist) {
					skipped = append(skipped, fmt.Sprintf("add %s: 已存在", c.Name))
					continue
				}
				return applied, skipped, err
			}
		}
		applied++
		modified[sc] = true
	}
	return applied, skipped, nil
}

// ReadByName 读取作用域内的单条笔记。模型可见的索引成员资格由 NewTool 的调用方决定。
func (s *Store) ReadByName(sc Scope, name string) (Note, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readByName(sc, name)
}

func (s *Store) readByName(sc Scope, name string) (Note, error) {
	if !nameRe.MatchString(name) {
		return Note{}, fmt.Errorf("name 不合法")
	}
	root, err := s.openScope(sc, false)
	if err != nil {
		return Note{}, err
	}
	defer root.Close()
	return readExactNote(root, sc, name+".md")
}

func readExactNote(root *os.Root, sc Scope, file string) (Note, error) {
	if err := requireExactName(root, file); err != nil {
		return Note{}, err
	}
	return readScopedNote(root, sc, file)
}

// 检查真实拼写,防止大小写不敏感的文件系统匹配到其他文件(例如 memory.md 与 MEMORY.md)。
func requireExactName(root *os.Root, name string) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == name {
			return nil
		}
	}
	return &os.PathError{Op: "lookup", Path: filepath.Join(root.Name(), name), Err: os.ErrNotExist}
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

// openScope 逐层验证目录,再以最终的 memory 目录为边界执行文件操作。
func (s *Store) openScope(sc Scope, create bool) (*os.Root, error) {
	base, err := s.openScopeBase(sc, create)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	return openChildDir(base, "memory", create)
}

func (s *Store) openScopeBase(sc Scope, create bool) (*os.Root, error) {
	switch sc {
	case ScopeUser:
		return openBaseDir(s.userDir, create)
	case ScopeProject:
		project, err := openBaseDir(s.projDir, false)
		if err != nil {
			return nil, err
		}
		defer project.Close()
		return openChildDir(project, ".eicode", create)
	default:
		return nil, fmt.Errorf("作用域 %q 不合法", sc)
	}
}

// openBaseDir 信任调用方给出的基础路径的上层(可含系统别名),但要求基础目录本身不是链接。
func openBaseDir(path string, create bool) (*os.Root, error) {
	if path == "" {
		return nil, fmt.Errorf("记忆目录不可用")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	parentPath := filepath.Dir(path)
	if parentPath == path {
		return os.OpenRoot(path)
	}
	if create {
		if err := os.MkdirAll(parentPath, 0o755); err != nil {
			return nil, err
		}
	}
	parent, err := os.OpenRoot(parentPath)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	return openChildDir(parent, filepath.Base(path), create)
}

func openChildDir(parent *os.Root, name string, create bool) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := parent.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s 不是普通目录", filepath.Join(parent.Name(), name))
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("目录 %s 在打开期间已变更", root.Name())
	}
	return root, nil
}

func openRegular(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s 不是普通文件", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		f.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("文件 %s 在打开期间已变更", name)
	}
	return f, opened, nil
}

func readRegular(root *os.Root, name string) ([]byte, os.FileInfo, error) {
	f, info, err := openRegular(root, name)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return data, info, err
}

// atomicWrite 使用同一 Root 内的临时文件和 rename。仅允许替换真实拼写相同的普通文件。
func atomicWrite(root *os.Root, name string, data []byte, exclusive bool) error {
	info, err := root.Lstat(name)
	if err == nil {
		if exclusive {
			return os.ErrExist
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s 不是普通文件", name)
		}
		if err := requireExactName(root, name); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmpName := "." + name + "." + rand.Text()
	tmp, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmpName)
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(0o644)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return root.Rename(tmpName, name)
}
