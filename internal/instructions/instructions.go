// Package instructions 加载手写的项目与用户指令(AGENTS.md):解析工作树根、
// 展开 @include、拦截越界引用,并把结果渲染为模型请求里的一块独立上下文。
// 内置系统提示词(eicode-prompts)不从仓库覆盖;这里只负责外部手写指令。
package instructions

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// FileName 入口文件名(工作树根与用户数据目录各一份)。
	FileName = "AGENTS.md"
	// MaxIncludeDepth @include 的最大跳转次数。
	MaxIncludeDepth = 4
	// MaxBytes 两层指令(含展开的引用)合计上限;超出时优先保留项目级内容。
	MaxBytes = 32 * 1024
)

var includeRe = regexp.MustCompile(`(?m)^[ \t]*@([^\s]+)[ \t]*$`)

// Source 一份已加载的指令来源。
type Source struct {
	Path    string // 入口文件路径
	Project bool   // 项目级(工作树根的 AGENTS.md)
	Lines   []Line
}

// Line 展开后的一条指令行及其来源(报告问题时定位到具体引用)。
type Line struct {
	Text string
	Path string
	N    int
}

// Problem 一条被跳过的引用及原因;不阻断其余内容。
type Problem struct {
	Ref    string
	Path   string
	N      int
	Reason string
}

// Bundle 一次加载的结果:项目级在前,用户级在后(冲突时项目级优先)。
type Bundle struct {
	Project           *Source // 无文件或未信任时为 nil
	User              *Source // 无文件时为 nil
	Problems          []Problem
	Truncated         bool
	projectFileExists bool
}

// HasProjectFile 报告工作树根是否存在项目级入口文件(不论是否已加载)。
func (b *Bundle) HasProjectFile() bool { return b.projectFileExists }

// IsEmpty 报告是否没有任何指令内容。
func (b *Bundle) IsEmpty() bool {
	return !b.hasLines(b.Project) && !b.hasLines(b.User)
}

func (b *Bundle) hasLines(s *Source) bool { return s != nil && len(s.Lines) > 0 }

// Render 渲染为模型可见的文本;空结果返回空串。
func (b *Bundle) Render() string {
	if b.IsEmpty() {
		return ""
	}
	var sb strings.Builder
	for _, s := range []*Source{b.Project, b.User} {
		if !b.hasLines(s) {
			continue
		}
		label := "user"
		if s.Project {
			label = "project"
		}
		fmt.Fprintf(&sb, "<instructions source=%q priority=%d>\n", label, map[bool]int{true: 1, false: 2}[s.Project])
		for _, l := range s.Lines {
			sb.WriteString(l.Text)
			sb.WriteByte('\n')
		}
		sb.WriteString("</instructions>\n")
	}
	if b.Truncated {
		sb.WriteString("<instructions_truncated>内容超出预算,已优先保留项目级指令。</instructions_truncated>\n")
	}
	if len(b.Problems) > 0 {
		sb.WriteString("<instructions_problems>\n")
		for _, p := range b.Problems {
			fmt.Fprintf(&sb, "- %s:%d: @%s: %s\n", p.Path, p.N, p.Ref, p.Reason)
		}
		sb.WriteString("</instructions_problems>\n")
	}
	return sb.String()
}

// HasProjectFile 报告 dir 下是否存在项目级入口文件。
func HasProjectFile(dir string) bool {
	return dir != "" && regularFile(filepath.Join(dir, FileName))
}

// LoadDirs 加载指定目录的指令，项目级受信任门槛限制。
func LoadDirs(projectDir, userDir string, trusted bool) *Bundle {
	b := &Bundle{}
	b.loadProject(projectDir, trusted)
	b.loadUserFrom(userDir)
	b.enforceBudget()
	return b
}

// Combine 合并独立加载的快照，按项目级优先应用总预算。
func Combine(project, user *Bundle) *Bundle {
	b := &Bundle{}
	if project != nil {
		b.Project, b.projectFileExists = project.Project, project.projectFileExists
		b.Problems = append(b.Problems, project.Problems...)
		b.Truncated = project.Truncated
	}
	if user != nil {
		b.User = user.User
		b.Problems = append(b.Problems, user.Problems...)
		b.Truncated = b.Truncated || user.Truncated
	}
	b.enforceBudget()
	return b
}

func (b *Bundle) loadProject(root string, trusted bool) {
	if root == "" {
		return
	}
	entry := filepath.Join(root, FileName)
	if !regularFile(entry) {
		return
	}
	b.projectFileExists = true
	if !trusted {
		return
	}
	b.Project = b.expand(entry, true, root)
}

func (b *Bundle) loadUserFrom(dir string) {
	if dir == "" {
		return
	}
	entry := filepath.Join(dir, FileName)
	if !regularFile(entry) {
		return
	}
	b.User = b.expand(entry, false, dir)
}

// expand 读取入口并展开 @include;base 是允许引用的范围(项目级=工作树根,用户级=用户数据目录)。
func (b *Bundle) expand(entry string, project bool, base string) *Source {
	resolvedBase, err := realpath(base)
	if err != nil {
		b.problem(entry, 0, "", "无法定位指令目录")
		return nil
	}
	resolvedEntry, err := realpath(entry)
	if err != nil || !withinBase(resolvedEntry, resolvedBase) {
		b.problem(entry, 0, "", "指令文件不在允许目录内")
		return nil
	}
	root, err := os.OpenRoot(resolvedBase)
	if err != nil {
		b.problem(entry, 0, "", "无法打开指令目录")
		return nil
	}
	defer root.Close()
	s := &Source{Path: resolvedEntry, Project: project}
	b.walk(root, resolvedEntry, 0, s, map[string]bool{})
	return s
}

// walk 递归展开一个文件;depth 为已发生的跳转次数。
func (b *Bundle) walk(root *os.Root, path string, depth int, s *Source, seen map[string]bool) {
	if seen[path] {
		return
	}
	seen[path] = true
	rel, err := filepath.Rel(root.Name(), path)
	if err != nil {
		b.problem(path, 0, "", "指令路径无效")
		return
	}
	raw, err := readInstruction(root, rel)
	if err != nil {
		b.problem(path, 0, "", "读取失败: "+err.Error())
		return
	}
	if len(raw) > MaxBytes {
		b.Truncated = true
		end := strings.LastIndexByte(string(raw[:MaxBytes]), '\n')
		raw = raw[:end+1]
	}
	lines := strings.Split(strings.TrimSuffix(decodeText(raw), "\n"), "\n")
	for i, line := range lines {
		m := includeRe.FindStringSubmatch(line)
		if m == nil {
			s.Lines = append(s.Lines, Line{Text: line, Path: path, N: i + 1})
			continue
		}
		ref := m[1]
		target, reason := resolveInclude(path, root.Name(), ref)
		if reason != "" {
			b.problem(path, i+1, ref, reason)
			continue
		}
		if depth >= MaxIncludeDepth {
			b.problem(path, i+1, ref, fmt.Sprintf("嵌套超过 %d 层", MaxIncludeDepth))
			continue
		}
		b.walk(root, target, depth+1, s, seen)
	}
}

func readInstruction(root *os.Root, rel string) ([]byte, error) {
	info, err := root.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("不是普通文件")
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxBytes+1))
}

func (b *Bundle) problem(path string, n int, ref, reason string) {
	b.Problems = append(b.Problems, Problem{Ref: ref, Path: path, N: n, Reason: reason})
}

// resolveInclude 解析一条引用:相对当前文件;拒绝绝对路径、URL、越界、非普通文件与符号链接逃逸。
func resolveInclude(current, base, ref string) (target, reason string) {
	if ref == "" {
		return "", "空引用"
	}
	if strings.Contains(ref, "://") {
		return "", "不支持 URL"
	}
	if strings.HasPrefix(ref, "~/") || ref == "~" {
		return "", "不支持 ~ 路径"
	}
	if filepath.IsAbs(ref) {
		return "", "不支持绝对路径"
	}
	abs := filepath.Join(filepath.Dir(current), filepath.FromSlash(ref))
	if !withinBase(abs, base) {
		return "", "超出允许目录"
	}
	real, err := realpath(abs)
	if err != nil {
		return "", "不存在或不可读"
	}
	if !withinBase(real, base) {
		return "", "符号链接指向允许目录之外"
	}
	if !regularFile(real) {
		return "", "不是普通文件"
	}
	return real, ""
}

func withinBase(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// realpath 解析符号链接(含中间目录);文件须存在。
func realpath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

func regularFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func decodeText(raw []byte) string {
	// 去掉 UTF-8 BOM。
	return strings.TrimPrefix(string(raw), "\uFEFF")
}

// enforceBudget 两级合计超过 MaxBytes 时截断用户级内容(项目级优先保留);
// 项目级单独就超限时再截项目级。
func (b *Bundle) enforceBudget() {
	total := sourceBytes(b.Project) + sourceBytes(b.User)
	if total <= MaxBytes {
		return
	}
	b.Truncated = true
	if remaining := MaxBytes - sourceBytes(b.Project); remaining > 0 {
		b.User = truncateSource(b.User, remaining)
		return
	}
	b.User = nil
	b.Project = truncateSource(b.Project, MaxBytes)
}

func sourceBytes(s *Source) int {
	if s == nil {
		return 0
	}
	n := 0
	for _, l := range s.Lines {
		n += len(l.Text) + 1
	}
	return n
}

func truncateSource(s *Source, budget int) *Source {
	if s == nil {
		return nil
	}
	out := &Source{Path: s.Path, Project: s.Project}
	n := 0
	for _, l := range s.Lines {
		if n+len(l.Text)+1 > budget {
			break
		}
		out.Lines = append(out.Lines, l)
		n += len(l.Text) + 1
	}
	return out
}
