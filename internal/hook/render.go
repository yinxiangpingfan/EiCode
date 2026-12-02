// render.go 上下文进入 hook 命令的三个通道:stdin JSON、环境变量、模板替换。截断只发生在
// 这一步——stdin 单字段 32 KiB、总量 256 KiB;环境变量与模板值单个 4 KiB;shell 模板的替换值
// 强制单引号转义,模型写的文本只是 shell 的一个字面量参数。
package hook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"eicode/internal/logx"
)

const (
	stdinFieldLimit = 32 << 10
	stdinTotalLimit = 256 << 10
	valueLimit      = 4 << 10
	runOutputLimit  = 2 << 10
	reasonLimit     = 2 << 10
	injectLimit     = 4 << 10
	truncatedMark   = "…[truncated]"
)

// envFields 进环境变量的短字段(长文本字段只走 stdin 与模板)。
var envFields = []string{
	"event", "tool_name", "session_id", "cwd", "mode", "model", "provider", "nested", "parent_tool",
	"is_error", "duration_ms", "end_reason", "request_kind", "source", "trigger", "perm_rule",
}

type renderMode int

const (
	modeShell renderMode = iota // 替换值单引号转义
	modeJSON                    // 替换值做 JSON 转义但不加引号(引号由规则作者写)
	modePlain                   // 原样
)

// renderTemplate 替换 {{字段路径}};未定义变量替换为空串。
func renderTemplate(s string, c Context, mode renderMode) string {
	var b strings.Builder
	last := 0
	for _, m := range placeholderRe.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(s[last:m[0]])
		b.WriteString(renderValue(lookup(c, s[m[2]:m[3]]), mode))
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func renderValue(v any, mode renderMode) string {
	if v == nil {
		return ""
	}
	var text string
	switch x := v.(type) {
	case string:
		text = clipString(x, valueLimit)
	case fmt.Stringer:
		text = clipString(x.String(), valueLimit)
	default:
		data, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		text = clipString(string(data), valueLimit)
	}
	switch mode {
	case modeShell:
		return shellQuote(text)
	case modeJSON:
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if enc.Encode(text) != nil {
			return ""
		}
		// Encode 的输出是带引号再加换行的 JSON 字符串;引号由规则作者在模板里写,这里只留转义后的内容
		out := strings.TrimRight(b.String(), "\n")
		if len(out) >= 2 {
			return out[1 : len(out)-1]
		}
		return ""
	}
	return text
}

// shellQuote 单引号包裹;内部的 ' 转成 '\”。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// clipString 按字节上限截断(退到 rune 边界)并加标记。
func clipString(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncatedMark
}

// clip 通用截断(拒绝原因等),超长加省略号。
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// buildStdin 渲染 stdin JSON:字符串字段超 32 KiB 截断并记入 _truncated;
// 总量超 256 KiB 时按体积从大到小丢弃顶层字段并记入 _dropped。
func buildStdin(c Context) []byte {
	truncated := map[string]bool{}
	out := make(map[string]any, len(c)+2)
	for k, v := range c {
		if s, ok := v.(string); ok && len(s) > stdinFieldLimit {
			out[k], truncated[k] = clipString(s, stdinFieldLimit), true
			continue
		}
		out[k] = v
	}
	if len(truncated) > 0 {
		out["_truncated"] = sortedKeys(truncated)
	}
	data, _ := marshalSorted(out)
	if len(data) <= stdinTotalLimit {
		return data
	}
	// 超总量:按字段体积从大到小丢弃,直到达标
	type sized struct {
		key string
		n   int
	}
	var sizes []sized
	for k, v := range out {
		if strings.HasPrefix(k, "_") {
			continue
		}
		b, _ := json.Marshal(v)
		sizes = append(sizes, sized{k, len(b)})
	}
	sort.Slice(sizes, func(i, j int) bool { return sizes[i].n > sizes[j].n })
	var dropped []string
	for _, s := range sizes {
		if len(data) <= stdinTotalLimit {
			break
		}
		delete(out, s.key)
		dropped = append(dropped, s.key)
		data, _ = marshalSorted(out)
	}
	if len(dropped) > 0 {
		out["_dropped"] = dropped
		data, _ = marshalSorted(out)
	}
	return data
}

// marshalSorted 键排序,输出确定(测试与日志友好)。
func marshalSorted(m map[string]any) ([]byte, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		vb, err := json.Marshal(m[k])
		if err != nil {
			return nil, err
		}
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// envVars 短字段进 EICODE_* 环境变量(单个 4 KiB)。
func envVars(c Context) []string {
	var out []string
	for _, f := range envFields {
		v, ok := c[f]
		if !ok || v == nil {
			continue
		}
		text := fmt.Sprint(v)
		if s, ok := v.(string); ok {
			text = s
		}
		out = append(out, "EICODE_"+envName(f)+"="+clipString(text, valueLimit))
	}
	return out
}

func envName(field string) string {
	var b strings.Builder
	for _, r := range field {
		switch {
		case r == '_':
			b.WriteRune(r)
		case unicode.IsUpper(r):
			b.WriteRune(r)
		default:
			b.WriteRune(unicode.ToUpper(r))
		}
	}
	return b.String()
}

// exists 文件是否存在。
func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// logRun 运行记录写日志:failed 进使用日志,其余进开发日志。
func logRun(run Run) {
	if run.Status == statusFailed {
		logx.Usage().Info("hook 失败", "rule", run.RuleID, "event", string(run.Event), "actions", run.Actions, "ms", run.ElapsedMS, "output", clip(run.Output, 512))
		return
	}
	logx.Dev().Info("hook", "rule", run.RuleID, "event", string(run.Event), "actions", run.Actions, "ms", run.ElapsedMS, "status", run.Status)
}
