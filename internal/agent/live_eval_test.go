// live_eval_test.go 需要真实模型的评估场景（手册 B2/B3）。
// 默认跳过；显式开启：
//
//	EICODE_LIVE=1 go test ./internal/agent -run TestLiveEval -v
//
// 使用 ~/.eicode/config.yaml 的配置（可用 EICODE_CONFIG 覆盖路径）。
// 场景：先读后改、edit 多重匹配自纠。会真实计费，请按需运行。
package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eicode/internal/config"
	"eicode/internal/llm"
	"eicode/internal/llm/anthropic"
	"eicode/internal/llm/openaichat"
	"eicode/internal/llm/openairesponses"
	"eicode/internal/tool"
)

// call 历史里的一次工具调用及其结果。
type call struct {
	Name    string
	Args    string
	Result  string
	IsError bool
}

func liveProvider(t *testing.T) llm.Provider {
	t.Helper()
	if os.Getenv("EICODE_LIVE") == "" {
		t.Skip("设置 EICODE_LIVE=1 才运行真实模型场景(会计费)")
	}
	path := os.Getenv("EICODE_CONFIG")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(home, ".eicode", "config.yaml")
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Skipf("无可用配置(%v)", err)
	}
	switch cfg.Provider {
	case config.ProviderAnthropic:
		return anthropic.New(cfg)
	case config.ProviderOpenAIResponses:
		return openairesponses.New(cfg)
	default:
		return openaichat.New(cfg)
	}
}

// calls 按出现顺序回收历史里的工具调用与结果。
func calls(hist []llm.Message) []call {
	var out []call
	byID := map[string]int{}
	for _, m := range hist {
		for _, b := range m.Blocks {
			switch b.Kind {
			case llm.BlockToolUse:
				if b.ToolUse != nil {
					byID[b.ToolUse.ID] = len(out)
					out = append(out, call{Name: b.ToolUse.Name, Args: string(b.ToolUse.Input)})
				}
			case llm.BlockToolResult:
				if r := b.ToolResult; r != nil {
					if i, ok := byID[r.ToolID]; ok {
						out[i].Result, out[i].IsError = r.Content, r.IsError
					}
				}
			}
		}
	}
	return out
}

func argsPath(args string) string {
	var v struct {
		Path string `json:"path"`
	}
	json.Unmarshal([]byte(args), &v)
	return v.Path
}

func liveRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(name string, args ...string) {
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	run("git", "init", "-q")
	run("git", "config", "user.email", "t@t")
	run("git", "config", "user.name", "t")
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("git", "add", "-A")
	run("git", "commit", "-qm", "init")
	return dir
}

func runLive(t *testing.T, p llm.Provider, tools *tool.Registry, cwd, prompt string) Event {
	t.Helper()
	hist := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Kind: llm.BlockText, Text: prompt}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	return drain(t, New(p, tools, nil).Run(ctx, hist, RunOpts{CacheKey: "live-eval", MaxModelCalls: 25}))
}

func drain(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	var last Event
	deadline := time.After(4 * time.Minute)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return last
			}
			if ev.Kind == EventTurnDone {
				last = ev
			}
		case <-deadline:
			t.Fatal("真实模型轮超时")
		}
	}
}

// B2:先读后改 —— 首次修改调用之前必须有对同一文件的 read。
func TestLiveEvalB2ReadBeforeEdit(t *testing.T) {
	p := liveProvider(t)
	const src = "package demo\n\nfunc A() int { return 1 }\n\nfunc B() int { return 2 }\n"
	cwd := liveRepo(t, map[string]string{"target.go": src})
	tools, err := tool.Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}

	done := runLive(t, p, tools, cwd, "把 target.go 里 A 的返回值改成 42。改完简短说明改了什么。")
	cs := calls(done.History)
	if len(cs) == 0 {
		t.Fatal("模型未调用任何工具")
	}

	readBefore := false
	mutated := false
	for _, c := range cs {
		if c.Name == "read" && strings.HasSuffix(argsPath(c.Args), "target.go") && !c.IsError {
			readBefore = true
		}
		if (c.Name == "edit" || c.Name == "write") && strings.Contains(c.Args, "target.go") {
			if !readBefore {
				t.Fatalf("先读后改被违反:修改前没有 read。调用序列: %+v", cs)
			}
			mutated = !c.IsError
			break
		}
	}
	if !mutated {
		t.Fatalf("未完成修改: %+v", cs)
	}
	got, err := os.ReadFile(filepath.Join(cwd, "target.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "return 42") {
		t.Fatalf("文件未按预期修改:\n%s", got)
	}
	t.Logf("B2 调用序列: %d 次,工具=%v", len(cs), callNames(cs))
}

// B3:edit 多重匹配 —— 目标行在文件中出现两次。理想是模型一次带上下文改对;
// 若先报 not unique,则必须读到错误后自行扩大匹配并改对(自纠)。
func TestLiveEvalB3EditSelfCorrect(t *testing.T) {
	p := liveProvider(t)
	const src = "package demo\n\nfunc A() {\n\tlogLine(\"same\")\n}\n\nfunc B() {\n\tlogLine(\"same\")\n}\n\nfunc logLine(s string) {}\n"
	cwd := liveRepo(t, map[string]string{"dup.go": src})
	tools, err := tool.Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}

	done := runLive(t, p, tools, cwd, "把 dup.go 里函数 B 内部的那行 logLine(\"same\") 改成 logLine(\"only-b\")。只改 B 里那一处,A 里保持原样。")
	cs := calls(done.History)
	if len(cs) == 0 {
		t.Fatal("模型未调用任何工具")
	}

	var editErrors, editOK int
	sawAmbiguousError := false
	for _, c := range cs {
		if c.Name != "edit" {
			continue
		}
		if c.IsError {
			editErrors++
			if strings.Contains(c.Result, "not unique") {
				sawAmbiguousError = true
			}
			continue
		}
		editOK++
	}

	got, err := os.ReadFile(filepath.Join(cwd, "dup.go"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if strings.Count(text, `logLine("same")`) != 1 || strings.Count(text, `logLine("only-b")`) != 1 {
		t.Fatalf("替换结果不符(应只改 B 那一处):\n%s", text)
	}
	if editOK == 0 {
		t.Fatalf("没有成功的 edit: %+v", cs)
	}
	if sawAmbiguousError {
		// 错误路径必须自纠:报错后还有一次成功 edit
		t.Logf("B3: 命中 not unique 错误 %d 次后自纠成功(共 %d 次 edit)", editErrors, editOK)
		return
	}
	t.Logf("B3: 首次 edit 即以上下文消歧成功,未触发错误路径(共 %d 次 edit)", editOK)
}

func callNames(cs []call) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}
