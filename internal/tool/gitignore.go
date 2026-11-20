// gitignore.go 手写轻量 .gitignore 匹配器(零依赖):
// 支持注释、空行、取反 !、仅目录尾部 /、锚定前导 / 与内部斜杠、
// * / ? / [...] 段内通配与 ** 跨段通配。语义子集对齐 git。
package tool

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// skipDirs 内置硬跳过目录(与 .gitignore 无关,永不进入)。
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true,
	"dist": true, "build": true,
}

type ignoreRule struct {
	negated  bool
	dirOnly  bool
	anchored bool
	re       *regexp.Regexp
}

type ignoreLayer struct {
	prefix string // 该 .gitignore 所在目录的项目相对前缀("" = 根),含尾 /
	rules  []ignoreRule
}

// parseGitignore 解析一个 .gitignore 文件内容;语法错误行跳过。
func parseGitignore(content string) (rules []ignoreRule) {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimRight(line, " \t")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r := ignoreRule{}
		if strings.HasPrefix(line, "!") {
			r.negated = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = line[1:]
		} else if strings.Contains(line, "/") {
			r.anchored = true
		}
		re, err := compileGlob(line)
		if err != nil {
			continue
		}
		r.re = re
		rules = append(rules, r)
	}
	return rules
}

// compileGlob 把 gitignore/glob 模式编译为「段感知」正则;
// 模式整体锚定(调用方决定是否再试后缀匹配)。
func compileGlob(pat string) (*regexp.Regexp, error) {
	parts := strings.Split(pat, "/")
	var sb strings.Builder
	sb.WriteString("^")
	prevDouble := false
	for i, s := range parts {
		if i > 0 && !prevDouble {
			sb.WriteString("/")
		}
		if s == "**" {
			if i == len(parts)-1 {
				sb.WriteString(".*")
				prevDouble = false
			} else {
				sb.WriteString("(?:.*/)?")
				prevDouble = true
			}
			continue
		}
		prevDouble = false
		sb.WriteString(translateSegment(s))
	}
	sb.WriteString("$")
	return regexp.Compile(sb.String())
}

// translateSegment 单段通配翻译:* → [^/]*,? → [^/],[...] 字符类保留。
func translateSegment(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '*':
			sb.WriteString("[^/]*")
		case '?':
			sb.WriteString("[^/]")
		case '[':
			j := i + 1
			neg := false
			if j < len(s) && (s[j] == '!' || s[j] == '^') {
				neg = true
				j++
			}
			k := j
			for k < len(s) && s[k] != ']' {
				k++
			}
			if k >= len(s) || strings.Contains(s[j:k], "/") {
				sb.WriteString(regexp.QuoteMeta("["))
				continue
			}
			sb.WriteString("[")
			if neg {
				sb.WriteString("^")
			}
			sb.WriteString(s[j:k])
			sb.WriteString("]")
			i = k
		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return sb.String()
}

// fileWalker 遍历项目文件:跳过内置目录,遵守逐目录 .gitignore。
type fileWalker struct {
	root    string // 绝对根
	layers  []ignoreLayer
}

// walkFiles 遍历 absRoot 下的文件(不含目录与 .gitignore 自身),
// 对每个未被忽略的文件回调 rel(相对 absRoot,斜杠分隔)。
func walkFiles(absRoot string, fn func(rel string)) error {
	w := &fileWalker{root: absRoot}
	return filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 单项错误(权限等)跳过不致命
		}
		rel, rerr := filepath.Rel(absRoot, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			w.push(rel)
			return nil
		}
		w.popTo(rel)
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return fs.SkipDir
			}
			if w.ignored(rel, true) {
				return fs.SkipDir
			}
			w.push(rel)
			return nil
		}
		if d.Name() == ".gitignore" {
			return nil
		}
		if w.ignored(rel, false) {
			return nil
		}
		fn(rel)
		return nil
	})
}

// push 进入目录时解析其中的 .gitignore(存在则压层)。
func (w *fileWalker) push(rel string) {
	p := w.root
	if rel != "." {
		p = filepath.Join(w.root, filepath.FromSlash(rel))
	}
	data, err := os.ReadFile(filepath.Join(p, ".gitignore"))
	if err != nil {
		return
	}
	rules := parseGitignore(string(data))
	if len(rules) == 0 {
		return
	}
	prefix := ""
	if rel != "." {
		prefix = rel + "/"
	}
	w.layers = append(w.layers, ignoreLayer{prefix: prefix, rules: rules})
}

// popTo 离开子树后弹出不再适用的层(DFS 字典序保证栈式回退正确)。
func (w *fileWalker) popTo(rel string) {
	for len(w.layers) > 0 {
		top := w.layers[len(w.layers)-1].prefix
		if top != "" && !strings.HasPrefix(rel+"/", top) {
			w.layers = w.layers[:len(w.layers)-1]
			continue
		}
		break
	}
}

// ignored 判断 rel(相对根)是否被忽略;深层的 .gitignore 后算,覆盖浅层,
// 同一文件内后匹配的规则胜出(含取反)。
func (w *fileWalker) ignored(rel string, isDir bool) bool {
	verdict := 0 // 0 无意见 1 忽略 -1 保留
	for _, layer := range w.layers {
		if layer.prefix != "" && !strings.HasPrefix(rel+"/", layer.prefix) {
			continue
		}
		trimmed := strings.TrimPrefix(rel, layer.prefix)
		res := 0
		for _, rule := range layer.rules {
			if rule.dirOnly && !isDir {
				continue
			}
			if !rule.matchPath(trimmed) {
				continue
			}
			if rule.negated {
				res = -1
			} else {
				res = 1
			}
		}
		if res != 0 {
			verdict = res
		}
	}
	return verdict == 1
}

// matchPath 锚定模式匹配整条路径;非锚定模式尝试每个段边界后缀。
func (r ignoreRule) matchPath(p string) bool {
	if r.anchored {
		return r.re.MatchString(p)
	}
	if r.re.MatchString(p) {
		return true
	}
	for {
		i := strings.Index(p, "/")
		if i < 0 {
			return false
		}
		p = p[i+1:]
		if r.re.MatchString(p) {
			return true
		}
	}
}
