package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"eicode/internal/llm"
)

// ---- 参数预检与签名渲染(远端工具的 inputSchema 来自服务端,没有 Go 结构体可解码)----

// paramSchema inputSchema 里用到的子集:顶层对象、属性、必填、enum、数组元素、是否允许多余字段。
type paramSchema struct {
	Type                 json.RawMessage         `json:"type"`
	Properties           map[string]*paramSchema `json:"properties"`
	Required             []string                `json:"required"`
	Enum                 []any                   `json:"enum"`
	Items                *paramSchema            `json:"items"`
	AdditionalProperties *bool                   `json:"additionalProperties"`
	Description          string                  `json:"description"`
}

func parseSchema(schema json.RawMessage) (*paramSchema, error) {
	if len(schema) == 0 {
		return &paramSchema{}, nil
	}
	var s paramSchema
	if err := json.Unmarshal(schema, &s); err != nil {
		return nil, fmt.Errorf("工具 schema 不是合法 JSON: %w", err)
	}
	return &s, nil
}

// types 返回 schema 声明的 JSON 类型集合(type 可为字符串或数组);未声明返回 nil。
func (s *paramSchema) types() []string {
	raw := strings.TrimSpace(string(s.Type))
	if raw == "" || raw == "null" {
		return nil
	}
	if raw[0] == '"' {
		var t string
		if json.Unmarshal(s.Type, &t) == nil {
			return []string{t}
		}
		return nil
	}
	var ts []string
	if json.Unmarshal(s.Type, &ts) == nil {
		return ts
	}
	return nil
}

// jsonKind 实际参数值的 JSON 类型。
func jsonKind(raw json.RawMessage) string {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return "missing"
	}
	switch raw[0] {
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	case '[':
		return "array"
	case '{':
		return "object"
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		if f == float64(int64(f)) && !strings.ContainsAny(string(raw), ".eE") {
			return "integer"
		}
		return "number"
	}
	return "unknown"
}

func kindMatches(want, got string) bool {
	if want == "number" && got == "integer" {
		return true
	}
	return want == got
}

// CheckArgs 按服务端给的 inputSchema 做顶层结构预检(不引入 JSON Schema 校验库):
// 参数必须是对象;required 齐全;已声明属性的基本类型相符;取值在 enum 内;
// additionalProperties 为 false 时不允许多余字段。返回面向模型的英文说明,
// 列出全部问题并附上签名,模型一次即可自纠。
func CheckArgs(name, description string, schema json.RawMessage, args json.RawMessage) error {
	if !isJSONObject(args) {
		return fmt.Errorf("%s: arguments must be a JSON object, got %s", name, describeJSON(args))
	}
	s, err := parseSchema(schema)
	if err != nil {
		return err
	}
	var given map[string]json.RawMessage
	if err := json.Unmarshal(args, &given); err != nil {
		return fmt.Errorf("%s: arguments must be a JSON object: %w", name, err)
	}
	var problems []string
	for _, k := range s.Required {
		if _, ok := given[k]; !ok {
			problems = append(problems, fmt.Sprintf("missing required argument %q", k))
		}
	}
	for k, v := range given {
		p, known := s.Properties[k]
		if !known {
			if s.AdditionalProperties != nil && !*s.AdditionalProperties {
				problems = append(problems, fmt.Sprintf("unknown argument %q", k))
			}
			continue
		}
		got := jsonKind(v)
		if types := p.types(); len(types) > 0 && got != "null" {
			ok := false
			for _, t := range types {
				if kindMatches(t, got) {
					ok = true
					break
				}
			}
			if !ok {
				problems = append(problems, fmt.Sprintf("argument %q must be %s, got %s", k, strings.Join(types, " | "), got))
			}
		}
		if len(p.Enum) > 0 && !inEnum(p.Enum, v) {
			problems = append(problems, fmt.Sprintf("argument %q must be one of %s", k, enumList(p.Enum)))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s.", name, strings.Join(problems, "; "))
	b.WriteString("\nSignature:\n" + RenderSignature(name, schema))
	if d := strings.TrimSpace(description); d != "" {
		b.WriteString("\nDescription: " + d)
	}
	return errors.New(b.String())
}

func inEnum(enum []any, raw json.RawMessage) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	for _, e := range enum {
		if a, _ := json.Marshal(e); string(a) == string(raw) || fmt.Sprint(e) == fmt.Sprint(v) {
			return true
		}
	}
	return false
}

func enumList(enum []any) string {
	parts := make([]string, 0, len(enum))
	for _, e := range enum {
		parts = append(parts, tsLiteral(e))
	}
	return strings.Join(parts, " | ")
}

func describeJSON(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 40 {
		s = s[:40] + "…"
	}
	if s == "" {
		return "nothing"
	}
	return strconv.Quote(s)
}

// RenderSignature 把 inputSchema 渲染成模型可读的 TypeScript 声明:
// 属性说明变成 /** */ 注释,非必填带 ?,enum 变成字面量联合。只渲染顶层与数组元素。
func RenderSignature(name string, schema json.RawMessage) string {
	s, err := parseSchema(schema)
	if err != nil || len(s.Properties) == 0 {
		return fmt.Sprintf("declare function %s(args: Record<string, unknown>): Promise<string>", name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "declare function %s(args: {\n", name)
	keys := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		keys = append(keys, k)
	}
	required := map[string]bool{}
	for _, k := range s.Required {
		required[k] = true
	}
	sort.Slice(keys, func(i, j int) bool { // 必填在前,其余按字母序:输出稳定
		if required[keys[i]] != required[keys[j]] {
			return required[keys[i]]
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		p := s.Properties[k]
		if d := strings.TrimSpace(p.Description); d != "" {
			for _, line := range strings.Split(d, "\n") {
				fmt.Fprintf(&b, "  /** %s */\n", line)
			}
		}
		optional := ""
		if !required[k] {
			optional = "?"
		}
		fmt.Fprintf(&b, "  %s%s: %s,\n", k, optional, p.tsType())
	}
	b.WriteString("}): Promise<string>")
	return b.String()
}

// tsType 属性的 TypeScript 类型;没有类型信息时给 unknown。
func (s *paramSchema) tsType() string {
	if len(s.Enum) > 0 {
		return enumList(s.Enum)
	}
	types := s.types()
	if len(types) == 0 {
		if s.Properties != nil {
			return "object"
		}
		return "unknown"
	}
	parts := make([]string, 0, len(types))
	for _, t := range types {
		switch t {
		case "integer", "number":
			parts = append(parts, "number")
		case "array":
			if s.Items != nil {
				return s.Items.tsType() + "[]"
			}
			parts = append(parts, "unknown[]")
		case "object":
			parts = append(parts, "object")
		default:
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " | ")
}

func tsLiteral(v any) string {
	switch x := v.(type) {
	case string:
		return strconv.Quote(x)
	case nil:
		return "null"
	}
	return fmt.Sprint(v)
}

// ---- 嵌套调用:复合工具(如 codemode 脚本)内部调用其它工具 ----

// Image 工具结果里的一张图片(类型别名,便于 mcp/codemode 只依赖 tool)。
type Image = llm.Image

// NestedResult 一次嵌套调用的结局。
type NestedResult struct {
	Result
	RuleID, Reason string // 权限证据(询问/拒绝/放行的判定与原因)
	Rejected       bool   // 被权限或用户拒绝:与工具自报的 IsError 区分
}

// NestedCaller 复合工具内部调用其它工具的入口:由 agent 实现(与模型直接调用走同一条
// 权限判定与执行路径,询问时挂起等应答),经 ctx 注入到工具的 Execute。
type NestedCaller interface {
	CallNested(ctx context.Context, name string, args json.RawMessage) NestedResult
}

type nestedCallerKey struct{}

// WithNestedCaller 把嵌套调用器放进 ctx。
func WithNestedCaller(ctx context.Context, c NestedCaller) context.Context {
	return context.WithValue(ctx, nestedCallerKey{}, c)
}

// NestedCallerFrom 取出 ctx 里的嵌套调用器;没有返回 nil。
func NestedCallerFrom(ctx context.Context) NestedCaller {
	c, _ := ctx.Value(nestedCallerKey{}).(NestedCaller)
	return c
}
