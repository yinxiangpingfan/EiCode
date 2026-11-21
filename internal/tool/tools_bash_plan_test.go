// tools_bash_plan_test.go 受限 Bash 白名单与受控执行测试。
package tool

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func planResult(t *testing.T, cwd, cmd string) Result {
	t.Helper()
	r, err := Builtin(cwd)
	if err != nil {
		t.Fatal(err)
	}
	return r.Execute(context.Background(), ModePlan, "bash", jsonCmd(cmd))
}

func jsonCmd(cmd string) []byte {
	b, _ := json.Marshal(cmd)
	return []byte(`{"command":` + string(b) + `}`)
}

func TestPlanBashAllowlistMatrix(t *testing.T) {
	cwd := t.TempDir()
	allowed := []string{
		"pwd",
		"ls",
		"ls -la",
		"ls subdir",
		"head -n 20 a.go",
		"head -5 a.go",
		"tail -n 3 log",
		"wc -l a.go",
		"wc -clw a.go",
		"git log",
		"git log -5",
		"git log -n 5 --oneline",
		"git log --stat HEAD",
		"git log -- a.go",
		"ls | head -2",
		"git log --oneline | head -3",
		`ls "my file.txt"`,
	}
	for _, cmd := range allowed {
		if _, err := parsePlanCommand(cmd); err != nil {
			t.Errorf("应放行 %q: %v", cmd, err)
		}
	}
	rejected := []string{
		"echo hi",                  // 未知命令
		"cat a.go",                 // 未知命令(read 工具的职责)
		"git status",               // 仅允许 git log
		"git log --format=%x",      // 未支持旗标
		"git log -x",               // 未支持旗标
		"ls -Z",                    // 未支持旗标
		"head -n x a.go",           // 数量参数非数字
		"wc -q",                    // 未支持旗标
		"go test ./...",            // 项目命令
		"bash -c 'rm -rf /'",       // 未知命令
		"rm -rf /",                 // 未知命令
		"ls > out.txt",             // 写重定向
		"ls >>out",                 // 追加重定向
		"head < in.txt",            // 输入重定向
		"ls; rm x",                 // 语句分隔
		"ls && rm x",               // 逻辑与
		"ls || true",               // 逻辑或
		"echo $(rm -rf /)",         // 命令替换
		"echo `rm x`",              // 反引号替换
		"ls $HOME",                 // 变量展开
		"ls *.go",                  // 通配展开
		"ls ~/x",                   // 波浪展开
		"ls | | head",              // 空管道段
		"| ls",                     // 空首段
		"ls |",                     // 空末段
		"git log --pretty=oneline", // 未支持旗标
		"find . -name x",           // 未知命令
		"grep foo bar",             // 未知命令(有 grep 工具)
		"make test",                // 项目脚本
		"./run.sh",                 // 项目脚本
		"ls 'unterminated",         // 未闭合引号
	}
	for _, cmd := range rejected {
		if _, err := parsePlanCommand(cmd); err == nil {
			t.Errorf("应拒绝 %q", cmd)
		}
	}
	_ = cwd
}

func TestPlanBashPipelineExec(t *testing.T) {
	cwd := t.TempDir()
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		os.WriteFile(filepath.Join(cwd, n), []byte(n+"\n"), 0o644)
	}
	res := planResult(t, cwd, "ls | head -2")
	if res.IsError {
		t.Fatalf("管道应可运行: %s", res.Content)
	}
	if !strings.Contains(res.Content, "a.txt") || !strings.Contains(res.Content, "b.txt") || strings.Contains(res.Content, "c.txt") {
		t.Fatalf("head -2 应截断输出: %s", res.Content)
	}
	if !strings.Contains(res.Content, "[exit 0]") {
		t.Fatalf("应附 exit 标记: %s", res.Content)
	}
}

func TestPlanBashRejectedDoesNotTouchDisk(t *testing.T) {
	cwd := t.TempDir()
	res := planResult(t, cwd, "ls > out.txt")
	if !res.IsError || !strings.Contains(res.Content, "plan mode") {
		t.Fatalf("重定向应被拒绝: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(cwd, "out.txt")); err == nil {
		t.Fatal("被拒绝的命令不得创建文件")
	}
}

func TestPlanBashNonZeroExitIsReported(t *testing.T) {
	cwd := t.TempDir()
	res := planResult(t, cwd, "head -1 missing.txt")
	if res.IsError {
		t.Fatalf("非零退出不是工具错误(与普通 bash 一致): %+v", res)
	}
	if !strings.Contains(res.Content, "[exit ") {
		t.Fatalf("应附退出码: %s", res.Content)
	}
}

func TestPlanBashGitLogNoPager(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用")
	}
	cwd := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@eicode.dev"},
		{"config", "user.name", "t"},
		{"commit", "--allow-empty", "-m", "first"},
		{"commit", "--allow-empty", "-m", "second"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	res := planResult(t, cwd, "git log --oneline")
	if res.IsError {
		t.Fatalf("git log 应可运行: %s", res.Content)
	}
	if !strings.Contains(res.Content, "second") || !strings.Contains(res.Content, "first") {
		t.Fatalf("git log 输出: %s", res.Content)
	}
	if strings.Contains(res.Content, "less") || strings.Contains(res.Content, "pager") {
		t.Fatalf("不应启动分页器: %s", res.Content)
	}
}

func TestBuildModeBashUnchanged(t *testing.T) {
	cwd := t.TempDir()
	r := NewRegistry(cwd)
	_ = r.Register(newBashTool(r))
	res := r.Execute(context.Background(), ModeBuild, "bash", jsonCmd("echo hello"))
	if res.IsError || !strings.Contains(res.Content, "hello") {
		t.Fatalf("普通模式 bash 应保持 bash -c 行为: %+v", res)
	}
}

func TestSpecsForModeIndependent(t *testing.T) {
	r, err := Builtin(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	build := r.SpecsFor(ModeBuild)
	if len(build) != 6 {
		t.Fatalf("普通模式应 6 个工具: %d", len(build))
	}
	plan := r.SpecsFor(ModePlan)
	if len(plan) != len(build) {
		t.Fatalf("Plan 声明应全量(不随模式裁剪): %d", len(plan))
	}
	for i := range build {
		if plan[i].Name != build[i].Name || plan[i].Description != build[i].Description ||
			string(plan[i].Schema) != string(build[i].Schema) {
			t.Fatalf("声明应字节级一致(保缓存): %s", plan[i].Name)
		}
	}
	// bash 描述静态说明 Plan 白名单(与 Build 同文)
	for _, td := range plan {
		if td.Name == "bash" && !strings.Contains(td.Description, "whitelisted read-only") {
			t.Fatalf("bash 描述应含 Plan 说明: %s", td.Description)
		}
	}
	// Plan 仍提供 write 声明,但执行层拒绝(见 TestPlanModeRejectsUnavailableTool)
}

func TestPlanModeRejectsUnavailableTool(t *testing.T) {
	r, err := Builtin(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res := r.Execute(context.Background(), ModePlan, "edit", []byte(`{"path":"x","old_text":"a","new_text":"b"}`))
	if !res.IsError || !strings.Contains(res.Content, "not available in plan mode") {
		t.Fatalf("Plan 应拒绝 edit: %+v", res)
	}
}
