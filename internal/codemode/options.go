package codemode

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"eicode/internal/prompts"
)

// scriptOptions 脚本首行 // @options 可覆盖的选项。
type scriptOptions struct {
	Timeout time.Duration
}

var (
	optionsLine = regexp.MustCompile(`^\s*//\s*@options:\s*(\{.*\})\s*$`)
	optionsHint = regexp.MustCompile(`^\s*//\s*@options:`)
)

// parseOptions 解析可选的首行选项,返回去掉该行后、行号不变的脚本正文
// (选项行替换为空行,堆栈里的行号与用户代码一致)。
func parseOptions(code string) (scriptOptions, string, error) {
	opts := scriptOptions{Timeout: DefaultTimeout}
	first, rest := code, ""
	if i := strings.IndexByte(code, '\n'); i >= 0 {
		first, rest = code[:i], code[i:]
	}
	m := optionsLine.FindStringSubmatch(first)
	if m == nil {
		if optionsHint.MatchString(first) {
			return opts, "", errors.New(prompts.CodemodeOptionsError("expected a JSON object"))
		}
		return opts, code, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(m[1]), &raw); err != nil {
		return opts, "", errors.New(prompts.CodemodeOptionsError(err.Error()))
	}
	for k, v := range raw {
		if k != "timeout_ms" {
			return opts, "", errors.New(prompts.CodemodeOptionsError(fmt.Sprintf("unknown field %q", k)))
		}
		var ms float64
		if err := json.Unmarshal(v, &ms); err != nil || ms <= 0 || ms != float64(int64(ms)) {
			return opts, "", errors.New(prompts.CodemodeOptionsError("timeout_ms must be a positive integer"))
		}
		opts.Timeout = time.Duration(ms) * time.Millisecond
		if opts.Timeout > MaxTimeout {
			return opts, "", errors.New(prompts.CodemodeOptionsError(fmt.Sprintf("timeout_ms must not exceed %d", MaxTimeout.Milliseconds())))
		}
	}
	return opts, rest, nil
}
