// fields.go 事件枚举与各事件的字段目录。条件表达式与模板只能引用目录里存在的字段;
// 加载时据此校验,运行时按同一路径取值。
package hook

import "strings"

// Event 事件名(封闭枚举,与 hooks.yaml 里的 event 字段一致)。
type Event string

const (
	AppStart         Event = "app_start"
	AppExit          Event = "app_exit"
	SessionStart     Event = "session_start"
	UserPromptSubmit Event = "user_prompt_submit"
	Stop             Event = "stop"
	PreModelRequest  Event = "pre_model_request"
	PostModelRequest Event = "post_model_request"
	PreToolUse       Event = "pre_tool_use"
	PostToolUse      Event = "post_tool_use"
	PostCompact      Event = "post_compact"
)

// Events 全部事件,按生命周期顺序。
var Events = []Event{
	AppStart, SessionStart, UserPromptSubmit, PreModelRequest, PostModelRequest,
	PreToolUse, PostToolUse, Stop, PostCompact, AppExit,
}

// IsEvent 报告 name 是否为合法事件名。
func IsEvent(name string) bool {
	for _, e := range Events {
		if string(e) == name {
			return true
		}
	}
	return false
}

// fieldType 字段值的类型。
type fieldType int

const (
	fString fieldType = iota
	fNumber
	fBool
	fObject
	fArray
	fAny // 对象的子路径:运行时按实际值比较
)

func (t fieldType) String() string {
	switch t {
	case fString:
		return "字符串"
	case fNumber:
		return "数字"
	case fBool:
		return "布尔"
	case fObject:
		return "对象"
	case fArray:
		return "数组"
	}
	return "任意标量"
}

// commonFields 所有事件都带的字段。
var commonFields = map[string]fieldType{
	"event": fString, "session_id": fString, "cwd": fString, "project_trusted": fBool,
	"mode": fString, "model": fString, "provider": fString,
}

// eventFields 各事件的专有字段(不含公共字段)。
var eventFields = map[Event]map[string]fieldType{
	PreToolUse: {"tool_name": fString, "tool_input": fObject, "nested": fBool, "parent_tool": fString, "perm_rule": fString},
	PostToolUse: {
		"tool_name": fString, "tool_input": fObject, "nested": fBool, "parent_tool": fString, "perm_rule": fString,
		"is_error": fBool, "result_preview": fString, "duration_ms": fNumber, "spill": fString,
	},
	UserPromptSubmit: {"user_text": fString},
	Stop:             {"end_reason": fString, "error": fString, "model_calls": fNumber, "usage": fObject},
	PreModelRequest:  {"request_kind": fString, "history_messages": fNumber},
	PostModelRequest: {
		"assistant_text": fString, "tool_calls": fArray, "usage": fObject,
	},
	SessionStart: {"source": fString},
	PostCompact:  {"trigger": fString, "before_tokens": fNumber, "after_tokens": fNumber},
}

// usageFields `usage` 对象的子字段(stop / post_model_request)。
var usageFields = map[string]fieldType{
	"input_tokens": fNumber, "output_tokens": fNumber, "cached_tokens": fNumber,
	"cache_write_tokens": fNumber, "elapsed_ms": fNumber,
}

// fieldOf 查事件 ev 上字段 path 的类型;第二个返回值说明字段是否存在。
// 只有工具参数(tool_input.<参数名>)的子路径是开放的,按 fAny 返回;usage 的子字段固定。
func fieldOf(ev Event, path string) (fieldType, bool) {
	if path == "" {
		return 0, false
	}
	root, rest, hasDot := strings.Cut(path, ".")
	if hasDot && rest == "" {
		return 0, false // 形如 tool_name. 的空子路径
	}
	t, ok := eventFields[ev][root]
	if !ok {
		t, ok = commonFields[root]
	}
	if !ok || !hasDot {
		return t, ok
	}
	if t != fObject || strings.Contains(rest, ".") {
		return 0, false
	}
	switch root {
	case "tool_input":
		return fAny, true
	case "usage":
		sub, ok := usageFields[rest]
		return sub, ok
	}
	return 0, false
}
