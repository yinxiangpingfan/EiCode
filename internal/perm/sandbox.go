// sandbox.go 工作区硬边界:文件类工具只允许落在允许根内活动。
// 允许根 = 项目根 + 系统临时目录 + 三层配置 sandbox.extra_roots 并集。
// 越界=终局拒绝;不是操作系统沙箱(bash 不受此约束,由档位与危险集兜底)。
package perm

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Sandbox 工作区边界(只读,构造时解析完毕)。
type Sandbox struct {
	cwd      string // 会话项目目录(已 resolveSymlinks)
	temp     string // 系统临时目录(已 resolveSymlinks)
	extra    []string
	readOnly []string // 只对只读工具(read/glob/grep)开放的根(如工具结果落盘目录)
}

// readOnlyFileTools 受只读根放行的工具:只读探索类,不含 write/edit。
var readOnlyFileTools = map[string]bool{"read": true, "glob": true, "grep": true}

// AddReadOnlyRoots 增加只读工具可访问的根(全部经符号链接解析)。
func (s *Sandbox) AddReadOnlyRoots(paths ...string) {
	for _, p := range paths {
		if v := resolveRootPath(p); v != "" {
			s.readOnly = append(s.readOnly, v)
		}
	}
	sort.Strings(s.readOnly)
}

// NewSandbox 建立边界。extra 中相对路径以 cwd 为基准;全部经符号链接解析。
func NewSandbox(cwd string, extra []string) *Sandbox {
	resolveRoot := func(p string) string {
		if p == "" {
			return ""
		}
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cwd, abs)
		}
		return resolveRootPath(abs)
	}
	s := &Sandbox{cwd: resolveRoot(cwd), temp: resolveRoot(os.TempDir())}
	for _, r := range extra {
		if v := resolveRoot(r); v != "" {
			s.extra = append(s.extra, v)
		}
	}
	sort.Strings(s.extra)
	return s
}

// roots 全部允许根(已解析、去重)。
func (s *Sandbox) roots() []string {
	out := []string{}
	seen := map[string]bool{}
	for _, r := range append([]string{s.cwd, s.temp}, s.extra...) {
		if r != "" && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// Hint 供拒绝文案展示的允许根摘要。
func (s *Sandbox) Hint() string {
	parts := make([]string, 0, 4)
	for i, r := range s.roots() {
		if i >= 3 {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, r)
	}
	return strings.Join(parts, ", ")
}

// Validate 检查请求路径是否落在允许根内。
// 返回 (true, 路径) 表示越界;路径用于错误文案。
func (s *Sandbox) Validate(toolName, requested string) (bool, string) {
	// glob 的 pattern 取通配前的静态基目录;grep 无 path 时搜索 cwd。
	path := requested
	if toolName == "glob" {
		path = globBaseDir(requested)
	}
	if path == "" {
		return false, ""
	}
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(s.cwd, abs)
	} else {
		abs = filepath.Clean(abs)
	}
	real := resolveTarget(abs)
	if s.within(real) || (readOnlyFileTools[toolName] && s.withinRoot(s.readOnly, real)) {
		return false, ""
	}
	return true, real
}

func (s *Sandbox) within(real string) bool { return s.withinRoot(s.roots(), real) }

func (s *Sandbox) withinRoot(roots []string, real string) bool {
	for _, root := range roots {
		if real == root || strings.HasPrefix(real, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// globBaseDir 取 glob pattern 中第一个通配符前的静态目录部分;
// 纯静态 pattern 返回原样。相对与绝对都保留原基准交给后续解析。
func globBaseDir(pattern string) string {
	if i := strings.IndexAny(pattern, "*?["); i >= 0 {
		pattern = pattern[:i]
		if j := strings.LastIndexAny(pattern, `/\`); j >= 0 {
			pattern = pattern[:j+1]
		} else {
			return "" // 通配在首段:相对当前目录,视为 cwd 内
		}
	}
	return pattern
}

// resolveTarget 解析符号链接(防 symlink 逃逸);目标不存在时回退解析
// 最近存在的祖先目录再拼回剩余部分(覆盖新建文件场景)。
func resolveTarget(abs string) string {
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	// 逐级上溯:找到最近存在的祖先,解析后拼回余下部分。
	dir, base := filepath.Split(abs)
	for dir != "" && dir != string(filepath.Separator) && dir != "." {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, base)
		}
		dir, base = filepath.Split(strings.TrimSuffix(dir, string(filepath.Separator)))
		if base == "" {
			break
		}
	}
	return filepath.Clean(abs) // 全链不存在:按字面路径判(相对 cwd 已并入)
}

// resolveRootPath 解析允许根本身(根不存在时按字面)。
func resolveRootPath(abs string) string {
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return filepath.Clean(abs)
}
