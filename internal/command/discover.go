// discover.go 命令发现:帮助文本、Tab 补全候选与状态栏常用提示。
// 三者都从同一个注册表派生,保证帮助、补全与分发一致。
package command

import (
	"sort"
	"strings"
	"unicode"
)

// HelpText 生成通用帮助:按注册顺序列出可见命令的用法、描述、别名与参数提示。
func HelpText(r *Registry) string {
	var b strings.Builder
	b.WriteString("可用命令(输入 /help <命令> 查看单项用法):\n")
	for _, e := range r.visible() {
		b.WriteString("  " + e.Usage())
		if aliases := aliasList(e); aliases != "" {
			b.WriteString("  (别名 " + aliases + ")")
		}
		b.WriteString("\n      " + e.Desc + "\n")
		if e.Args != "" {
			b.WriteString("      参数: " + e.Args + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// HelpFor 生成单项用法:名称、用法、参数提示、描述与别名。
// key 可带或不带前缀 /;第二个返回值表示是否找到(含隐藏命令)。
func HelpFor(r *Registry, key string) (string, bool) {
	e, ok := r.Lookup(strings.TrimPrefix(strings.TrimSpace(key), "/"))
	if !ok {
		return "", false
	}
	var b strings.Builder
	b.WriteString("/" + e.Name + " — " + e.Desc + "\n")
	b.WriteString("用法: " + e.Usage() + "\n")
	if e.Args != "" {
		b.WriteString("参数: " + e.Args + "\n")
	}
	if aliases := aliasList(e); aliases != "" {
		b.WriteString("别名: " + aliases + "\n")
	}
	if e.Hidden {
		b.WriteString("(此命令不列入通用帮助与 Tab 候选)\n")
	}
	return strings.TrimRight(b.String(), "\n"), true
}

func aliasList(e *Entry) string {
	if len(e.Aliases) == 0 {
		return ""
	}
	parts := make([]string, 0, len(e.Aliases))
	for _, a := range e.Aliases {
		parts = append(parts, "/"+a)
	}
	return strings.Join(parts, " ")
}

// Candidate 一条补全候选。
type Candidate struct {
	Insert  string // 按下补全后要替换草稿的文本(含前缀 /)
	Desc    string
	Args    string
	Canonic string // 所属命令的规范名
}

// Complete 按草稿前缀返回候选(仅可见命令,名称与别名均参与前缀匹配,同一命令只出现一次)。
// 第二个返回值表示草稿是否处于可补全位置:输入以 / 开头、命令名尚未结束(无空白分隔)。
func Complete(r *Registry, draft string) ([]Candidate, bool) {
	trimmed := strings.TrimLeftFunc(draft, unicode.IsSpace)
	if !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") {
		return nil, false
	}
	body := trimmed[1:]
	if strings.IndexFunc(body, unicode.IsSpace) >= 0 {
		return nil, false // 已进入参数位置
	}
	prefix := strings.ToLower(body)
	var out []Candidate
	for _, e := range r.visible() {
		// 优先级:完全匹配的名称/别名 > 匹配前缀的规范名 > 其余别名(按声明顺序)。
		var pick string
		for _, k := range e.keys {
			if k == prefix && prefix != "" {
				pick = k
				break
			}
		}
		if pick == "" {
			if strings.HasPrefix(e.keys[0], prefix) {
				pick = e.keys[0]
			} else {
				for _, k := range e.keys[1:] {
					if strings.HasPrefix(k, prefix) {
						pick = k
						break
					}
				}
			}
		}
		if pick == "" {
			continue
		}
		out = append(out, Candidate{Insert: "/" + pick, Desc: e.Desc, Args: e.Args, Canonic: e.keys[0]})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Insert != out[j].Insert {
			return out[i].Insert < out[j].Insert
		}
		return out[i].Canonic < out[j].Canonic
	})
	return out, true
}

// StatusHints 返回可见命令声明的状态栏提示,按注册顺序。
func StatusHints(r *Registry) []string {
	var out []string
	for _, e := range r.visible() {
		if e.Status != "" {
			out = append(out, e.Status)
		}
	}
	return out
}

// HelpCommand 内置 /help:从注册表生成帮助。
func HelpCommand() Spec {
	return Spec{
		Name: "help", Aliases: []string{"?", "h"},
		Desc:     "列出可用命令,或查看某条命令的用法",
		Usage:    "/help [命令]",
		Args:     "命令名或别名(可省略)",
		Mode:     Local,
		Status:   "/help 帮助",
		Validate: optionalSingleArg,
		Run: func(env Env, v any) {
			key := v.(string)
			if key == "" {
				env.Notice(HelpText(env.Commands()))
				env.Status("可用命令见上方;/help <命令> 查看单项用法")
				return
			}
			if text, ok := HelpFor(env.Commands(), key); ok {
				env.Notice(text)
				env.Status("用法见上方")
			} else {
				env.Notice("没有这条命令: /" + strings.TrimPrefix(key, "/") + ";输入 /help 查看可用命令")
				env.Status("没有这条命令;/help 查看可用命令")
			}
		},
	}
}
