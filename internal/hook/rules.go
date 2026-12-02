// rules.go hooks.yaml 的解析与校验:以 yaml.Node 读取以拿到行号;一条规则不合法则整个文件
// 不生效,错误带文件、行号、规则 id 与原因。两层文件各自独立加载,互不影响。
package hook

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Paths 两层规则文件的路径;Project 为空表示没有项目级文件。
type Paths struct {
	User    string
	Project string
}

// LayerSummary /hooks 与启动提示用的一层状态。
type LayerSummary struct {
	Name    string // user | project
	Path    string
	Rules   int
	Loaded  bool   // 上次加载解析成功(项目级还要求已信任)
	Exists  bool   // 文件当前是否存在
	Ignored bool   // 文件存在但项目未信任而被忽略
	Err     string // 最近一次加载错误(空 = 无)
}

// rule 编译后的一条规则。
type rule struct {
	ID      string
	Event   Event
	If      exprNode // nil = 无条件
	Reject  bool
	Reason  string
	Once    bool
	Timeout time.Duration // 0 = 按事件缺省
	Actions []*action
	Layer   string
	Line    int
}

// action 一个动作;只保留与类型相关的字段。
type action struct {
	Type    string // command | http | inject
	Command string
	Async   bool
	Inject  bool // command 专用:stdout 作为注入正文
	Timeout time.Duration
	URL     string
	Method  string
	Headers map[string]string
	Body    string
	Text    string
	Line    int
}

// layer 一层文件的加载结果。
type layer struct {
	name   string
	path   string
	rules  []*rule
	loaded bool
	err    error
}

const (
	actCommand = "command"
	actHTTP    = "http"
	actInject  = "inject"
)

// loadLayer 读取并校验一层文件。文件不存在不是错误(loaded=false, err=nil);
// 解析或校验失败时 loaded=false 且 err 带定位信息,这一层的规则全部不生效。
// ids 用于两层间的 id 唯一性:键为 id,值为首次出现的位置描述。
func loadLayer(path, name string, ids map[string]string) *layer {
	l := &layer{name: name, path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return l
		}
		l.err = fmt.Errorf("%s: 读取失败: %w", path, err)
		return l
	}
	rules, errs := parseHooks(data, path, name, ids)
	if len(errs) > 0 {
		l.err = joinErrs(errs)
		return l
	}
	l.rules, l.loaded = rules, true
	return l
}

func joinErrs(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	var b strings.Builder
	for i, e := range errs {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(e.Error())
		if i == 4 {
			fmt.Fprintf(&b, ";(另有 %d 处)", len(errs)-5)
			break
		}
	}
	return errors.New(b.String())
}

// parseHooks 解析文件内容并逐条校验;返回全部错误而不是遇到第一个就停。
func parseHooks(data []byte, path, layerName string, ids map[string]string) ([]*rule, []error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil // 空文件
		}
		return nil, []error{fmt.Errorf("%s: YAML 解析失败: %w", path, err)}
	}
	root := documentRoot(&doc)
	if root == nil {
		return nil, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, []error{fmt.Errorf("%s:%d: 顶层必须是映射(hooks: [...])", path, root.Line)}
	}
	var seq *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Value != "hooks" {
			return nil, []error{fmt.Errorf("%s:%d: 未知顶层字段 %q(只接受 hooks)", path, k.Line, k.Value)}
		}
		if v.Kind != yaml.SequenceNode {
			return nil, []error{fmt.Errorf("%s:%d: hooks 必须是列表", path, v.Line)}
		}
		seq = v
	}
	if seq == nil {
		return nil, []error{fmt.Errorf("%s:%d: 缺少 hooks", path, root.Line)}
	}
	var rules []*rule
	var errs []error
	for _, item := range seq.Content {
		r, err := parseRule(item, path, layerName)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prev, dup := ids[r.ID]; dup {
			errs = append(errs, fmt.Errorf("%s:%d: 规则 %q 的 id 与 %s 重复", path, r.Line, r.ID, prev))
			continue
		}
		ids[r.ID] = fmt.Sprintf("%s:%d", path, r.Line)
		rules = append(rules, r)
	}
	return rules, errs
}

// documentRoot 取文档根(空文档返回 nil)。
func documentRoot(doc *yaml.Node) *yaml.Node {
	if doc == nil || len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	if root.Tag == "!!null" {
		return nil
	}
	return root
}

// mappingPairs 把映射节点拆成键值对。
func mappingPairs(n *yaml.Node) ([]*yaml.Node, []*yaml.Node) {
	var ks, vs []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		ks, vs = append(ks, n.Content[i]), append(vs, n.Content[i+1])
	}
	return ks, vs
}

func isNull(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && n.Tag == "!!null" }

// parseRule 解析并校验一条规则。
func parseRule(n *yaml.Node, path, layerName string) (*rule, error) {
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s:%d: 规则必须是映射", path, n.Line)
	}
	r := &rule{Layer: layerName, Line: n.Line}
	var evName string
	var ifSrc string
	ifSeen := false
	var actionNodes []*yaml.Node
	var seen map[string]bool
	ks, vs := mappingPairs(n)
	for i := range ks {
		k, v := ks[i], vs[i]
		if seen == nil {
			seen = map[string]bool{}
		}
		if seen[k.Value] {
			return nil, fmt.Errorf("%s:%d: 字段 %q 重复", path, k.Line, k.Value)
		}
		seen[k.Value] = true
		switch k.Value {
		case "id":
			if err := v.Decode(&r.ID); err != nil || r.ID == "" {
				return nil, fmt.Errorf("%s:%d: id 必须是非空字符串", path, k.Line)
			}
		case "event":
			if err := v.Decode(&evName); err != nil {
				return nil, fmt.Errorf("%s:%d: event 必须是字符串", path, k.Line)
			}
		case "if":
			ifSeen = true
			if err := v.Decode(&ifSrc); err != nil {
				return nil, fmt.Errorf("%s:%d: if 必须是字符串(建议用引号包住整条表达式)", path, k.Line)
			}
		case "reject":
			if err := v.Decode(&r.Reject); err != nil {
				return nil, fmt.Errorf("%s:%d: reject 必须是 true/false", path, k.Line)
			}
		case "reason":
			if err := v.Decode(&r.Reason); err != nil {
				return nil, fmt.Errorf("%s:%d: reason 必须是字符串", path, k.Line)
			}
		case "once":
			if err := v.Decode(&r.Once); err != nil {
				return nil, fmt.Errorf("%s:%d: once 必须是 true/false", path, k.Line)
			}
		case "timeout":
			sec, err := decodeSeconds(v)
			if err != nil {
				return nil, fmt.Errorf("%s:%d: timeout %v(须为 1–600 的整数秒)", path, k.Line, err)
			}
			r.Timeout = sec
		case "action":
			if v.Kind == yaml.MappingNode {
				actionNodes = []*yaml.Node{v}
			} else if v.Kind == yaml.SequenceNode {
				actionNodes = v.Content
			} else {
				return nil, fmt.Errorf("%s:%d: action 必须是动作或动作列表", path, v.Line)
			}
		case "enabled":
			return nil, fmt.Errorf("%s:%d: 没有 enabled 字段:不用的规则请删除或注释", path, k.Line)
		default:
			return nil, fmt.Errorf("%s:%d: 未知字段 %q", path, k.Line, k.Value)
		}
	}
	if r.ID == "" {
		return nil, fmt.Errorf("%s:%d: 缺少 id", path, n.Line)
	}
	if !IsEvent(evName) {
		return nil, fmt.Errorf("%s:%d: 规则 %s: 未知事件 %q(可用: %s)", path, n.Line, r.ID, evName, strings.Join(eventNames(), " "))
	}
	r.Event = Event(evName)
	if ifSeen && strings.TrimSpace(ifSrc) == "" {
		return nil, fmt.Errorf("%s:%d: 规则 %s: if 不能为空;无条件触发请省略 if", path, n.Line, r.ID)
	}
	expr, err := compileExpr(ifSrc, r.Event)
	if err != nil {
		return nil, fmt.Errorf("%s:%d: 规则 %s: %v", path, n.Line, r.ID, err)
	}
	r.If = expr
	if r.Reject && r.Event != PreToolUse {
		return nil, fmt.Errorf("%s:%d: 规则 %s: reject 只允许在 %s 上", path, n.Line, r.ID, PreToolUse)
	}
	if r.Reject && strings.TrimSpace(r.Reason) == "" {
		return nil, fmt.Errorf("%s:%d: 规则 %s: reject 必须带 reason(回灌给模型的拒绝原因)", path, n.Line, r.ID)
	}
	if !r.Reject && r.Reason != "" {
		return nil, fmt.Errorf("%s:%d: 规则 %s: reason 只与 reject 一起使用", path, n.Line, r.ID)
	}
	if r.Once && r.Event == PreToolUse {
		return nil, fmt.Errorf("%s:%d: 规则 %s: %s 上不允许 once(拦截规则跑一次后就失效)", path, n.Line, r.ID, PreToolUse)
	}
	for _, an := range actionNodes {
		a, err := parseAction(an, path, r)
		if err != nil {
			return nil, err
		}
		r.Actions = append(r.Actions, a)
	}
	return r, nil
}

func eventNames() []string {
	out := make([]string, len(Events))
	for i, e := range Events {
		out[i] = string(e)
	}
	return out
}

func decodeSeconds(v *yaml.Node) (time.Duration, error) {
	var sec int
	if err := v.Decode(&sec); err != nil {
		return 0, errors.New("不是整数")
	}
	if sec < 1 || sec > 600 {
		return 0, fmt.Errorf("%d 超出范围", sec)
	}
	return time.Duration(sec) * time.Second, nil
}

// parseAction 解析并校验一个动作。
func parseAction(n *yaml.Node, path string, r *rule) (*action, error) {
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s:%d: 规则 %s: 动作必须是映射", path, n.Line, r.ID)
	}
	a := &action{Line: n.Line}
	var typ string
	var bodyNode *yaml.Node
	ks, vs := mappingPairs(n)
	for i := range ks {
		k, v := ks[i], vs[i]
		switch k.Value {
		case "type":
			if err := v.Decode(&typ); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: type 必须是字符串", path, k.Line, r.ID)
			}
		case "command":
			if err := v.Decode(&a.Command); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: command 必须是字符串", path, k.Line, r.ID)
			}
		case "async":
			if err := v.Decode(&a.Async); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: async 必须是 true/false", path, k.Line, r.ID)
			}
		case "inject":
			if err := v.Decode(&a.Inject); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: inject 必须是 true/false", path, k.Line, r.ID)
			}
		case "timeout":
			sec, err := decodeSeconds(v)
			if err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: timeout %v(须为 1–600 的整数秒)", path, k.Line, r.ID, err)
			}
			a.Timeout = sec
		case "url":
			if err := v.Decode(&a.URL); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: url 必须是字符串", path, k.Line, r.ID)
			}
		case "method":
			if err := v.Decode(&a.Method); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: method 必须是字符串", path, k.Line, r.ID)
			}
		case "headers":
			if err := v.Decode(&a.Headers); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: headers 必须是字符串映射", path, k.Line, r.ID)
			}
		case "body":
			bodyNode = v
		case "text":
			if err := v.Decode(&a.Text); err != nil {
				return nil, fmt.Errorf("%s:%d: 规则 %s: text 必须是字符串", path, k.Line, r.ID)
			}
		default:
			if typ == "subagent" || k.Value == "subagent" {
				return nil, fmt.Errorf("%s:%d: 规则 %s: 未知动作类型 subagent(子 Agent 动作不在当前设计里)", path, k.Line, r.ID)
			}
			return nil, fmt.Errorf("%s:%d: 规则 %s: 未知动作字段 %q", path, k.Line, r.ID, k.Value)
		}
	}
	if bodyNode != nil {
		if bodyNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("%s:%d: 规则 %s: body 必须是字符串(JSON 文本)", path, bodyNode.Line, r.ID)
		}
		a.Body = bodyNode.Value
	}
	if typ == "" {
		return nil, fmt.Errorf("%s:%d: 规则 %s: 动作缺少 type", path, n.Line, r.ID)
	}
	switch typ {
	case actCommand:
		if strings.TrimSpace(a.Command) == "" {
			return nil, fmt.Errorf("%s:%d: 规则 %s: command 动作必填 command", path, n.Line, r.ID)
		}
		if err := checkPlaceholders(a.Command, r.Event, path, n.Line, r.ID, true); err != nil {
			return nil, err
		}
	case actHTTP:
		if strings.TrimSpace(a.URL) == "" {
			return nil, fmt.Errorf("%s:%d: 规则 %s: http 动作必填 url", path, n.Line, r.ID)
		}
		a.Method = strings.ToUpper(strings.TrimSpace(a.Method))
		if a.Method == "" {
			a.Method = "POST"
		}
		for _, s := range append([]string{a.URL, a.Body}, mapValues(a.Headers)...) {
			if err := checkPlaceholders(s, r.Event, path, n.Line, r.ID, false); err != nil {
				return nil, err
			}
		}
	case actInject:
		if strings.TrimSpace(a.Text) == "" {
			return nil, fmt.Errorf("%s:%d: 规则 %s: inject 动作必填 text", path, n.Line, r.ID)
		}
		if a.Inject {
			return nil, fmt.Errorf("%s:%d: 规则 %s: inject: true 只用于 command 动作", path, n.Line, r.ID)
		}
		if err := checkPlaceholders(a.Text, r.Event, path, n.Line, r.ID, false); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%s:%d: 规则 %s: 未知动作类型 %q(可用: command | http | inject)", path, n.Line, r.ID, typ)
	}
	if a.Inject && typ != actCommand {
		return nil, fmt.Errorf("%s:%d: 规则 %s: inject: true 只用于 command 动作", path, n.Line, r.ID)
	}
	if a.Async && r.Event == PreToolUse {
		return nil, fmt.Errorf("%s:%d: 规则 %s: %s 上的动作不允许 async", path, n.Line, r.ID, PreToolUse)
	}
	a.Type = typ
	return a, nil
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

var placeholderRe = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_.]*)\s*\}\}`)

// checkPlaceholders 校验模板里的占位符:字段须存在于该事件;shell 模式下占位符不得紧邻引号
// (替换值自带单引号,外面再包引号会让值里的 ; 露出来)。
func checkPlaceholders(s string, ev Event, path string, line int, id string, shell bool) error {
	for _, m := range placeholderRe.FindAllStringSubmatchIndex(s, -1) {
		name := s[m[2]:m[3]]
		if _, ok := fieldOf(ev, name); !ok {
			return fmt.Errorf("%s:%d: 规则 %s: 事件 %s 没有字段 %q(占位符 {{%s}})", path, line, id, ev, name, name)
		}
		if !shell {
			continue
		}
		if m[0] > 0 && (s[m[0]-1] == '\'' || s[m[0]-1] == '"') || m[1] < len(s) && (s[m[1]] == '\'' || s[m[1]] == '"') {
			return fmt.Errorf("%s:%d: 规则 %s: 占位符 {{%s}} 旁边不要再写引号——替换值自带单引号,去掉引号即可", path, line, id, name)
		}
	}
	return nil
}
