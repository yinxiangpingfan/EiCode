package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func mustRegistry(t *testing.T) (*Registry, string) {
	t.Helper()
	cwd := t.TempDir()
	r, err := Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	return r, cwd
}

func run(t *testing.T, r *Registry, name, args string) Result {
	t.Helper()
	res := r.Execute(context.Background(), ModeBuild, name, json.RawMessage(args))
	return res
}

func TestRegistryChain(t *testing.T) {
	r, _ := mustRegistry(t)

	// 未知工具
	res := run(t, r, "nope", `{}`)
	if !res.IsError || !strings.Contains(res.Content, "Unknown tool") {
		t.Fatalf("unknown tool: %+v", res)
	}

	// 参数不是 JSON 对象
	res = run(t, r, "read", `"path"`)
	if !res.IsError || !strings.Contains(res.Content, "JSON object") {
		t.Fatalf("non-object args: %+v", res)
	}

	// Validate 失败不执行 Execute
	res = run(t, r, "bash", `{"command":""}`)
	if !res.IsError || !strings.Contains(res.Content, "command must not be empty") {
		t.Fatalf("empty command: %+v", res)
	}
	res = run(t, r, "bash", `{"command":"touch PROBE","timeout_ms":10}`)
	if !res.IsError || !strings.Contains(res.Content, "timeout_ms must be between") {
		t.Fatalf("bad timeout: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(r.Cwd(), "PROBE")); !os.IsNotExist(err) {
		t.Fatal("validate 失败后不应执行")
	}

	// 重名注册
	if err := r.Register(newBashTool(r)); err == nil {
		t.Fatal("重复注册应报错")
	}

	// Specs 顺序与字段
	specs := r.Specs()
	if len(specs) != 6 || specs[0].Name != "read" || specs[5].Name != "bash" {
		t.Fatalf("specs: %+v", specs)
	}
	if specs[0].Schema == nil || specs[0].Description == "" {
		t.Fatal("spec 缺 schema/description")
	}
}

func TestReadLineNumbersAndPaging(t *testing.T) {
	r, _ := mustRegistry(t)
	os.WriteFile(filepath.Join(r.Cwd(), "a.txt"), []byte("l1\nl2\nl3\n"), 0o644)

	res := run(t, r, "read", `{"path":"a.txt"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	if !strings.Contains(res.Content, "     1\tl1") || !strings.Contains(res.Content, "lines 1-3 of 3") {
		t.Fatalf("行号/页脚: %s", res.Content)
	}

	res = run(t, r, "read", `{"path":"a.txt","offset":2}`)
	if !strings.Contains(res.Content, "     2\tl2") || !strings.Contains(res.Content, "lines 2-3 of 3") {
		t.Fatalf("offset: %s", res.Content)
	}

	// offset 越界
	res = run(t, r, "read", `{"path":"a.txt","offset":9}`)
	if res.IsError || !strings.Contains(res.Content, "past the end") {
		t.Fatalf("offset 越界: %+v", res)
	}

	// 大文件截断提示继续
	big := make([]byte, 0, 60<<10)
	for i := 0; i < 3000; i++ {
		big = append(big, []byte("0123456789abcdef\n")...)
	}
	os.WriteFile(filepath.Join(r.Cwd(), "big.txt"), big, 0o644)
	res = run(t, r, "read", `{"path":"big.txt"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	if !strings.Contains(res.Content, "use offset=") {
		t.Fatalf("截断无续读提示: %q", tail(res.Content, 200))
	}

	// 二进制
	os.WriteFile(filepath.Join(r.Cwd(), "bin"), []byte{0x00, 0x01, 0x02}, 0o644)
	res = run(t, r, "read", `{"path":"bin"}`)
	if !res.IsError || !strings.Contains(res.Content, "binary") {
		t.Fatalf("二进制: %+v", res)
	}
}

func TestReadByteBudgetPreservesContiguousPages(t *testing.T) {
	r, cwd := mustRegistry(t)
	const total = 3000
	var file strings.Builder
	for line := 1; line <= total; line++ {
		fmt.Fprintf(&file, "row %d %s\n", line, strings.Repeat("x", 40))
	}
	if err := os.WriteFile(filepath.Join(cwd, "big.txt"), []byte(file.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	for offset := 1; offset <= total; {
		res := run(t, r, "read", fmt.Sprintf(`{"path":"big.txt","offset":%d}`, offset))
		if res.IsError || len(res.Content) > MaxResultBytes {
			t.Fatalf("offset %d: %d-byte page, error=%t", offset, len(res.Content), res.IsError)
		}
		rows := strings.Split(res.Content, "\n")
		if len(rows) < 2 || strings.Contains(res.Content, "[truncated ") {
			t.Fatalf("offset %d: page has no rows or was truncated in the middle", offset)
		}
		for i, row := range rows[:len(rows)-1] {
			line := offset + i
			if want := fmt.Sprintf("%6d\trow %d %s", line, line, strings.Repeat("x", 40)); row != want {
				t.Fatalf("line %d: got %q, want %q", line, row, want)
			}
		}
		last := offset + len(rows) - 2
		if last > total {
			t.Fatalf("page extends past EOF: last line %d", last)
		}
		footer := fmt.Sprintf("[big.txt: lines %d-%d of %d", offset, last, total)
		if last < total {
			footer += fmt.Sprintf("; use offset=%d to continue", last+1)
		}
		if got := rows[len(rows)-1]; got != footer+"]" {
			t.Fatalf("footer: got %q, want %q", got, footer+"]")
		}
		offset = last + 1
	}
}

func TestReadOversizedLineMarksPreviewAndContinues(t *testing.T) {
	r, cwd := mustRegistry(t)
	if err := os.WriteFile(filepath.Join(cwd, "wide.txt"), []byte(strings.Repeat("\u754c", MaxResultBytes)+"\nafter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, r, "read", `{"path":"wide.txt"}`)
	if res.IsError || len(res.Content) > MaxResultBytes || !utf8.ValidString(res.Content) ||
		!strings.Contains(res.Content, "[line truncated]\n[wide.txt: lines 1-1 of 2; use offset=2 to continue]") {
		t.Fatalf("invalid oversized-line preview: error=%t, bytes=%d, tail=%q", res.IsError, len(res.Content), tail(res.Content, 160))
	}
	res = run(t, r, "read", `{"path":"wide.txt","offset":2}`)
	if res.IsError || res.Content != "     2\tafter\n[wide.txt: lines 2-2 of 2]" {
		t.Fatalf("could not resume after oversized line: %+v", res)
	}
}

func TestEditValidateDoesNotReadFile(t *testing.T) {
	r, _ := mustRegistry(t)
	edit, ok := r.Get("edit")
	if !ok {
		t.Fatal("edit is not registered")
	}
	args := json.RawMessage(`{"path":"missing.txt","old_text":"before","new_text":"after"}`)
	if err := edit.Validate(args); err != nil {
		t.Fatalf("valid parameters must pass even when the target does not exist: %v", err)
	}
	res := r.Execute(context.Background(), ModeBuild, "edit", args)
	if !res.IsError || !strings.Contains(res.Content, "edit missing.txt failed:") {
		t.Fatalf("execution should report the failed read: %+v", res)
	}
}

func TestEditUniqueMatch(t *testing.T) {
	r, _ := mustRegistry(t)
	os.WriteFile(filepath.Join(r.Cwd(), "f.go"), []byte("alpha\nbeta\nalpha\ngamma\n"), 0o644)

	// 0 匹配
	res := run(t, r, "edit", `{"path":"f.go","old_text":"delta","new_text":"x"}`)
	if !res.IsError || res.Diff != "" || !strings.Contains(res.Content, "not found") {
		t.Fatalf("0 匹配: %+v", res)
	}

	// 多匹配:报行号
	res = run(t, r, "edit", `{"path":"f.go","old_text":"alpha","new_text":"x"}`)
	if !res.IsError || res.Diff != "" || !strings.Contains(res.Content, "2 occurrences") || !strings.Contains(res.Content, "line(s) 1, 3") {
		t.Fatalf("多匹配: %+v", res)
	}
	data, _ := os.ReadFile(filepath.Join(r.Cwd(), "f.go"))
	if string(data) != "alpha\nbeta\nalpha\ngamma\n" {
		t.Fatal("失败的 edit 不得改文件")
	}

	// 唯一匹配:替换成功
	res = run(t, r, "edit", `{"path":"f.go","old_text":"beta","new_text":"BETA"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	data, _ = os.ReadFile(filepath.Join(r.Cwd(), "f.go"))
	if string(data) != "alpha\nBETA\nalpha\ngamma\n" {
		t.Fatalf("替换结果: %q", data)
	}
	if !strings.Contains(res.Content, "line 2") {
		t.Fatalf("成功文案缺行号: %s", res.Content)
	}

	// old == new
	res = run(t, r, "edit", `{"path":"f.go","old_text":"a","new_text":"a"}`)
	if !res.IsError || !strings.Contains(res.Content, "identical") {
		t.Fatalf("old==new: %+v", res)
	}

	// CRLF 文件按 LF 匹配(pi #355 同款容错)
	os.WriteFile(filepath.Join(r.Cwd(), "crlf.txt"), []byte("one\r\ntwo\r\n"), 0o644)
	res = run(t, r, "edit", `{"path":"crlf.txt","old_text":"two","new_text":"TWO"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	data, _ = os.ReadFile(filepath.Join(r.Cwd(), "crlf.txt"))
	if string(data) != "one\r\nTWO\r\n" {
		t.Fatalf("CRLF 保持: %q", data)
	}
}

func TestWriteCreatesDirs(t *testing.T) {
	r, _ := mustRegistry(t)
	res := run(t, r, "write", `{"path":"a/b/c.txt","content":"hello"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	data, err := os.ReadFile(filepath.Join(r.Cwd(), "a/b/c.txt"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("write: %v %q", err, data)
	}
}

func TestGitignoreRespected(t *testing.T) {
	r, _ := mustRegistry(t)
	cwd := r.Cwd()
	os.MkdirAll(filepath.Join(cwd, "sub"), 0o755)
	os.MkdirAll(filepath.Join(cwd, "node_modules/pkg"), 0o755)
	os.WriteFile(filepath.Join(cwd, "keep.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(cwd, "skip.log"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(cwd, "sub/inner.go"), []byte("target"), 0o644)
	os.WriteFile(filepath.Join(cwd, "sub/root-only.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(cwd, "node_modules/pkg/hidden.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(cwd, ".gitignore"), []byte("*.log\n"), 0o644)
	os.WriteFile(filepath.Join(cwd, "sub/.gitignore"), []byte("root-only.txt\n"), 0o644)

	// glob 尊重 .gitignore 与内置跳过
	res := run(t, r, "glob", `{"pattern":"**/*.go"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	if !strings.Contains(res.Content, "keep.go") || !strings.Contains(res.Content, "sub/inner.go") {
		t.Fatalf("glob 漏文件: %s", res.Content)
	}
	if strings.Contains(res.Content, "hidden.go") {
		t.Fatal("node_modules 应被内置跳过")
	}

	res = run(t, r, "glob", `{"pattern":"**/*.log"}`)
	if !strings.Contains(res.Content, "No files matched") {
		t.Fatalf("*.log 应被 gitignore: %s", res.Content)
	}

	// 子目录 .gitignore 只影响子目录
	res = run(t, r, "glob", `{"pattern":"**/root-only.txt"}`)
	if !strings.Contains(res.Content, "No files matched") {
		t.Fatalf("子目录 gitignore: %s", res.Content)
	}

	// grep 同样尊重
	res = run(t, r, "grep", `{"pattern":"target"}`)
	if res.IsError || !strings.Contains(res.Content, "sub/inner.go:1:target") {
		t.Fatalf("grep: %+v", res)
	}
	res = run(t, r, "grep", `{"pattern":"x"}`)
	if strings.Contains(res.Content, "skip.log") || strings.Contains(res.Content, "hidden.go") {
		t.Fatalf("grep 应忽略: %s", res.Content)
	}

	// 取反 !
	os.WriteFile(filepath.Join(cwd, ".gitignore"), []byte("*.txt\n!keep.txt\n"), 0o644)
	os.WriteFile(filepath.Join(cwd, "keep.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(cwd, "drop.txt"), []byte("x"), 0o644)
	res = run(t, r, "glob", `{"pattern":"*.txt"}`)
	if !strings.Contains(res.Content, "keep.txt") || strings.Contains(res.Content, "drop.txt") {
		t.Fatalf("取反: %s", res.Content)
	}

	// 锚定与非锚定
	os.WriteFile(filepath.Join(cwd, ".gitignore"), []byte("/top.go\ndirind/\n"), 0o644)
	os.WriteFile(filepath.Join(cwd, "top.go"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(cwd, "a/dirind"), 0o755)
	os.WriteFile(filepath.Join(cwd, "a/dirind/f.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(cwd, "a/top.go"), []byte("x"), 0o644)
	res = run(t, r, "glob", `{"pattern":"**/*.go"}`)
	if strings.Contains(res.Content, "top.go\n") && strings.Contains(res.Content, "\ntop.go") {
		// top.go 根与子目录同名都出现则锚定失败;正确:仅 a/top.go
	}
	if !strings.Contains(res.Content, "a/top.go") || strings.Contains(res.Content, "dirind") {
		t.Fatalf("锚定/仅目录: %s", res.Content)
	}
	lines := strings.Split(strings.TrimSpace(res.Content), "\n")
	for _, l := range lines {
		if strings.HasSuffix(l, "top.go") && l != "a/top.go" && l != "keep.go" {
			// 根 top.go 被锚定忽略 — 不应出现(除非 footer)
		}
	}
	if strings.Contains(res.Content, "\ntop.go\n") || strings.HasPrefix(res.Content, "top.go\n") {
		t.Fatalf("根 /top.go 应被锚定忽略: %s", res.Content)
	}
}

func TestGrepRegexAndSingleFile(t *testing.T) {
	r, _ := mustRegistry(t)
	os.WriteFile(filepath.Join(r.Cwd(), "code.go"), []byte("func A() {}\nfunc B() {}\n"), 0o644)

	// 非法正则在 Validate 阶段拦下
	res := run(t, r, "grep", `{"pattern":"func ("}`)
	if !res.IsError || !strings.Contains(res.Content, "invalid regular expression") {
		t.Fatalf("非法正则: %+v", res)
	}

	res = run(t, r, "grep", `{"pattern":"func [AB]","path":"code.go"}`)
	if res.IsError || !strings.Contains(res.Content, "code.go:1:func A() {}") {
		t.Fatalf("单文件 grep: %+v", res)
	}
}

func TestGrepReportsOmittedMatches(t *testing.T) {
	for _, scope := range []struct{ name, path string }{
		{"file", "matches.txt"}, {"directory", "."},
	} {
		for _, count := range []int{200, 250} {
			t.Run(fmt.Sprintf("%s/%d", scope.name, count), func(t *testing.T) {
				r, cwd := mustRegistry(t)
				data := strings.Repeat("NEEDLE\n", count)
				if err := os.WriteFile(filepath.Join(cwd, "matches.txt"), []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
				args := fmt.Sprintf(`{"path":%q,"pattern":"NEEDLE"}`, scope.path)
				res := run(t, r, "grep", args)
				if res.IsError {
					t.Fatal(res.Content)
				}
				const footer = "\n[stopped after 200 matches]"
				if got, want := strings.HasSuffix(res.Content, footer), count > 200; got != want {
					t.Fatalf("truncation footer present=%t, want %t; tail=%q", got, want, tail(res.Content, 100))
				}
				matches := strings.Split(strings.TrimSuffix(res.Content, footer), "\n")
				if len(matches) != 200 || matches[199] != "matches.txt:200:NEEDLE" {
					t.Fatalf("expected the first 200 matches; got %d rows, tail=%q", len(matches), tail(res.Content, 100))
				}
			})
		}
	}
}

func TestBashOutputAndTimeout(t *testing.T) {
	r, _ := mustRegistry(t)

	res := run(t, r, "bash", `{"command":"echo out; echo err >&2; exit 3"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	if !strings.Contains(res.Content, "out") || !strings.Contains(res.Content, "err") || !strings.Contains(res.Content, "[exit 3]") {
		t.Fatalf("bash 输出: %s", res.Content)
	}

	// cwd 生效
	res = run(t, r, "bash", `{"command":"pwd"}`)
	if !strings.Contains(res.Content, r.Cwd()) {
		t.Fatalf("bash cwd: %s vs %s", res.Content, r.Cwd())
	}

	// 超时杀进程
	start := time.Now()
	res = run(t, r, "bash", `{"command":"echo started; sleep 5; echo unreachable","timeout_ms":1000}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	if !strings.Contains(res.Content, "[timeout: killed after") {
		t.Fatalf("超时: %s", res.Content)
	}
	if !strings.HasPrefix(res.Content, "started\n") || strings.Contains(res.Content, "unreachable") {
		t.Fatalf("unexpected output on timeout: %s", res.Content)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("1s timeout returned after %v", elapsed)
	}
}

func TestResultTruncation(t *testing.T) {
	r, _ := mustRegistry(t)
	res := run(t, r, "bash", `{"command":"head -c 200000 /dev/zero | tr '\\0' 'x'"}`)
	if res.IsError {
		t.Fatal(res.Content)
	}
	if len(res.Content) > MaxResultBytes+512 {
		t.Fatalf("截断失效: %d", len(res.Content))
	}
	if !strings.Contains(res.Content, "[truncated") {
		t.Fatal("缺截断标记")
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
