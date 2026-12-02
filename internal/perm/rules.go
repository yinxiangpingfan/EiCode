// rules.go 三层规则文件与信任门槛。
// local(.eicode/permissions.local.yaml,最高) → project(.eicode/permissions.yaml)
// → user(~/.eicode/permissions.yaml,最低);项目内两层首次生效前需目录信任。
// 「始终允许」写入 local 层;层内规则按书写顺序后写覆盖先写;
// deny 三层都扫(任何层命中即拒),ask/allow 按 local → project → user
// 首个命中层生效。bash 规则按子命令判定:deny/ask 命中任一子命令即中,
// allow 须覆盖每个非只读子命令;切分不安全时只认整串匹配。
package perm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"eicode/internal/tool"
)

// Effect 规则效果。
type Effect string

const (
	EffectAllow Effect = "allow"
	EffectDeny  Effect = "deny"
	EffectAsk   Effect = "ask"
)

// Rule 一条用户规则。
type Rule struct {
	Tool    string `yaml:"tool" json:"tool"`
	Pattern string `yaml:"pattern" json:"pattern"`
	Effect  Effect `yaml:"effect" json:"effect"`
}

// fileSchema 三层文件共用的 YAML 结构(user 层多 mode 字段)。
type fileSchema struct {
	Mode    string      `yaml:"mode"`
	Sandbox sandboxYAML `yaml:"sandbox"`
	Rules   []Rule      `yaml:"rules"`
}

type sandboxYAML struct {
	ExtraRoots []string `yaml:"extra_roots"`
}

// Layers 三层规则的加载结果(已按信任状态过滤)。
type Layers struct {
	paths         Paths
	local         []Rule
	project       []Rule
	user          []Rule
	localLoaded   bool
	projectLoaded bool
	userLoaded    bool
	extraRoots    map[string][]string // layer → extra_roots(local/project/user)
	defaultMode   Mode
	NeedTrust     bool // 解析成功的项目内权限文件因未信任而被忽略
}

// LoadLayers 读取三层文件;解析失败的那一层按空处理(权限放行不受单层损坏拖累,
// 但 deny 层损坏会少一层防护——记 stderr 即可,不阻断启动)。
func LoadLayers(p Paths) (*Layers, error) {
	l := &Layers{paths: p, extraRoots: map[string][]string{}, defaultMode: ModeDefault}
	trusted := pathExists(p.Trust)

	project, projectOK := readLayer(p.Project)
	local, localOK := readLayer(p.Local)
	// 未信任:项目内两层整体忽略(用户级照常)。
	l.NeedTrust = !trusted && (projectOK || localOK)
	if trusted && projectOK {
		l.projectLoaded = true
		l.project = project.Rules
		l.extraRoots["project"] = project.Sandbox.ExtraRoots
	}
	if trusted && localOK {
		l.localLoaded = true
		l.local = local.Rules
		l.extraRoots["local"] = local.Sandbox.ExtraRoots
	}
	if f, ok := readLayer(p.User); ok {
		l.userLoaded = true
		l.user = f.Rules
		l.extraRoots["user"] = f.Sandbox.ExtraRoots
		if m, valid := ParseMode(f.Mode); valid {
			l.defaultMode = m
		}
	}
	return l, nil
}

func pathExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func readLayer(path string) (fileSchema, bool) {
	var f fileSchema
	if path == "" {
		return f, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return f, false // 不存在:正常,空层
	}
	if err := yaml.Unmarshal(raw, &f); err != nil {
		fmt.Fprintf(os.Stderr, "eicode: 权限文件解析失败(已忽略该层): %s: %v\n", path, err)
		return fileSchema{}, false
	}
	// 只保留 effect 合法的规则,静默丢弃坏行。
	out := f.Rules[:0]
	for _, r := range f.Rules {
		switch r.Effect {
		case EffectAllow, EffectDeny, EffectAsk:
			if r.Tool != "" {
				out = append(out, r)
			}
		}
	}
	f.Rules = out
	return f, true
}

// MarkTrusted 写信任标记。
func (l *Layers) MarkTrusted() error {
	if l.paths.Trust == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(l.paths.Trust), 0o755); err != nil {
		return err
	}
	return os.WriteFile(l.paths.Trust, []byte("trusted\n"), 0o600)
}

// AppendAlways 把提议规则写入 local 层(去重);文件不存在则创建并带说明头。
func (l *Layers) AppendAlways(r Rule) error {
	path := l.paths.Local
	if path == "" {
		return fmt.Errorf("本地权限文件路径未配置")
	}
	var f fileSchema
	if raw, err := os.ReadFile(path); err == nil {
		_ = yaml.Unmarshal(raw, &f) // 已有文件:尽力解析,坏文件走重建
	}
	for _, exist := range f.Rules {
		if exist.Tool == r.Tool && exist.Pattern == r.Pattern && exist.Effect == r.Effect {
			return nil // 已存在,不重复写
		}
	}
	f.Rules = append(f.Rules, r)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var sb strings.Builder
	sb.WriteString("# eicode 本地权限规则(个人覆盖,不提交版本控制)。\n")
	sb.WriteString("# 「始终允许」的审批结果自动追加在这里;也可手动维护。\n")
	sb.WriteString("# 可用工具: bash / read / write / edit / glob / grep;效果: allow / deny / ask。\n")
	out, err := yaml.Marshal(&f)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte(sb.String()), out...), 0o600)
}

// SandboxRoots 三层 extra_roots 的并集(相对路径以 cwd 为基准,交给 Sandbox 解析)。
func (l *Layers) SandboxRoots(cwd string) []string {
	seen := map[string]bool{}
	var out []string
	for _, layer := range []string{"user", "project", "local"} {
		for _, r := range l.extraRoots[layer] {
			if r == "" || seen[r] {
				continue
			}
			seen[r] = true
			if !filepath.IsAbs(r) {
				r = filepath.Join(cwd, r)
			}
			out = append(out, r)
		}
	}
	return out
}

// readonlySubcommands allow 覆盖判定时免检的只读子命令。
var readonlySubcommands = map[string]bool{
	"pwd": true, "ls": true, "head": true, "tail": true, "wc": true,
	"cat": true, "echo": true, "true": true, "false": true, "grep": true,
	"find": true, "sort": true, "uniq": true, "sed": false, "awk": false,
	"git": true, // git 只读子命令见 gitReadOnly
}

var gitReadOnly = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "branch": true,
	"remote": true, "tag": true, "rev-parse": true, "ls-files": true,
	"describe": true, "blame": true, "shortlog": true,
}

func subcommandReadOnly(seg []string) bool {
	if len(seg) == 0 {
		return false
	}
	name := seg[0]
	if name == "git" && len(seg) >= 2 {
		return gitReadOnly[seg[1]]
	}
	return readonlySubcommands[name]
}

// Match 在三层里按效果与顺序找命中规则。
// deny:三层都扫,任何层命中即中(返回最早层);ask/allow:local → project →
// user 首个命中层生效。bash 按子命令聚合(见 matchBash)。
func (l *Layers) Match(effect Effect, toolName string, args json.RawMessage) (layer string, rule *Rule) {
	orders := [][]Rule{l.local, l.project, l.user}
	names := []string{"local", "project", "user"}
	for i, rules := range orders {
		if r, ok := matchIn(rules, effect, toolName, args); ok {
			return names[i], r
		}
		// deny 语义:任何层命中即拒——matchIn 已按层返回;跨层无需合并。
	}
	return "", nil
}

func matchIn(rules []Rule, effect Effect, toolName string, args json.RawMessage) (*Rule, bool) {
	subj, hasSubj := subject(toolName, args)
	if toolName == "bash" && hasSubj {
		return matchBash(rules, effect, subj)
	}
	for i := len(rules) - 1; i >= 0; i-- { // 层内后写覆盖先写
		r := rules[i]
		if r.Effect != effect || !toolMatches(r.Tool, toolName) {
			continue
		}
		// 没有判定主体(MCP 工具的参数里没有 command/path/pattern)时只认通配 pattern:
		// 按 server 或按工具名写的规则不依赖参数。
		if (!hasSubj && r.Pattern != "*") || !patternMatch(r.Pattern, subj, toolName) {
			continue
		}
		return &r, true
	}
	return nil, false
}

// toolMatches 规则的工具字段是否覆盖本次工具:精确名、"*" 全部,或尾部 * 的前缀通配
// (如 mcp__grafana__* 覆盖该 server 的全部工具)。
func toolMatches(ruleTool, toolName string) bool {
	return ruleTool == "*" || ruleTool == toolName ||
		(strings.HasSuffix(ruleTool, "*") && strings.HasPrefix(toolName, strings.TrimSuffix(ruleTool, "*")))
}

// matchBash bash 规则:deny/ask 命中任一子命令即中;allow 须覆盖每个
// 非只读子命令;切分不安全时只认整串匹配。
func matchBash(rules []Rule, effect Effect, cmd string) (*Rule, bool) {
	segs, err := tool.SplitPipeline(cmd)
	if err != nil {
		// 整串匹配(仅无通配的精确 pattern 或前缀 *)。
		// allow 不做整串兜底:解析不安全时宁可不放行(走档位基线询问)。
		if effect == EffectAllow {
			return nil, false
		}
		for i := len(rules) - 1; i >= 0; i-- {
			r := rules[i]
			if r.Effect != effect || !toolMatches(r.Tool, "bash") {
				continue
			}
			if patternMatch(r.Pattern, cmd, "bash") {
				return &r, true
			}
		}
		return nil, false
	}
	if effect == EffectAllow {
		// allow:须覆盖每个非只读子命令,且至少一条规则命中任一段。
		var matched *Rule
		for _, seg := range segs {
			segCmd := strings.Join(seg, " ")
			var hit *Rule
			for i := len(rules) - 1; i >= 0; i-- {
				r := rules[i]
				if r.Effect != effect || !toolMatches(r.Tool, "bash") {
					continue
				}
				if patternMatch(r.Pattern, segCmd, "bash") {
					hit = &rules[i]
					break
				}
			}
			if hit != nil {
				matched = hit
			} else if !subcommandReadOnly(seg) {
				return nil, false // 非只读子命令未被覆盖
			}
		}
		return matched, matched != nil
	}
	// deny/ask:任一子命令命中即中
	for _, seg := range segs {
		for i := len(rules) - 1; i >= 0; i-- {
			r := rules[i]
			if r.Effect != effect || !toolMatches(r.Tool, "bash") {
				continue
			}
			if patternMatch(r.Pattern, strings.Join(seg, " "), "bash") {
				return &r, true
			}
		}
	}
	return nil, false
}

// patternMatch 模式匹配:前缀形 "git status *"(subject==prefix 或
// startsWith(prefix+" "));路径形含 ** 与 *(相对 cwd 内路径);否则逐字相等。
func patternMatch(pattern, subj, toolName string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, " *") {
		prefix := strings.TrimSuffix(pattern, "*")
		prefix = strings.TrimSuffix(prefix, " ")
		return subj == prefix || strings.HasPrefix(subj, prefix+" ")
	}
	if strings.ContainsAny(pattern, "*?[") {
		return globMatch(pattern, subj)
	}
	return pattern == subj
}

// globMatch 轻量通配:** 跨段、* 单段内、? 单字符;大小写敏感。
func globMatch(pattern, subj string) bool {
	return globSegs(strings.Split(pattern, "/"), strings.Split(subj, "/"))
}

// GlobMatch 导出路径形通配匹配供 hook 引擎的条件表达式复用(与规则匹配同一实现)。
func GlobMatch(pattern, subj string) bool { return globMatch(pattern, subj) }

func globSegs(pat, s []string) bool {
	p, i := 0, 0
	star, consumed := -1, 0
	for i < len(s) {
		switch {
		case p < len(pat) && pat[p] == "**":
			star, consumed = p, i
			p++
		case p < len(pat) && segMatch(pat[p], s[i]):
			p++
			i++
		case star >= 0:
			consumed++
			p, i = star+1, consumed
		default:
			return false
		}
	}
	for p < len(pat) && pat[p] == "**" {
		p++
	}
	return p == len(pat)
}

func segMatch(pat, s string) bool {
	p, i := 0, 0
	star, consumed := -1, 0
	for i < len(s) {
		switch {
		case p < len(pat) && pat[p] == '*':
			star, consumed = p, i
			p++
		case p < len(pat) && (pat[p] == '?' || pat[p] == s[i]):
			p++
			i++
		case star >= 0:
			consumed++
			p, i = star+1, consumed
		default:
			return false
		}
	}
	for p < len(pat) && pat[p] == '*' {
		p++
	}
	return p == len(pat)
}
