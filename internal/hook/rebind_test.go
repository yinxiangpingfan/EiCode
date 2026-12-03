package hook

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEngineRebindSwitchesHooksAndCwdPreservingQueueAndOnce(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := filepath.Join(mainDir, ".eicode", "worktrees", "wt-1")
	if err := os.MkdirAll(filepath.Join(mainDir, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtDir, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	mainYAML := `
hooks:
  - id: main-once
    event: user_prompt_submit
    once: true
    action:
      - type: inject
        text: "from-main"
`
	wtYAML := `
hooks:
  - id: main-once
    event: user_prompt_submit
    once: true
    action:
      - type: inject
        text: "should-not-refire"
  - id: wt-pwd
    event: user_prompt_submit
    action:
      - type: command
        command: "pwd"
        inject: true
`
	if err := os.WriteFile(filepath.Join(mainDir, ".eicode", "hooks.yaml"), []byte(mainYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".eicode", "hooks.yaml"), []byte(wtYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := New(mainDir, Paths{Project: filepath.Join(mainDir, ".eicode", "hooks.yaml")}, Options{
		Trusted: func() bool { return true },
	})
	ctx := context.Background()

	// 在主仓库触发一次 main-once（留在投递队列里未取走）
	eng.Fire(ctx, UserPromptSubmit, Context{"session_id": "s1"})
	if eng.PendingReminders() != 1 {
		t.Fatalf("PendingReminders before Rebind = %d, want 1", eng.PendingReminders())
	}

	// Rebind 到 Worktree：队列保留、onceDone 保留、命令在 wtDir 执行
	eng.Rebind(wtDir, wtDir)
	if eng.Cwd() != wtDir {
		t.Fatalf("Cwd = %q, want %q", eng.Cwd(), wtDir)
	}
	eng.Fire(ctx, UserPromptSubmit, Context{"session_id": "s1"})
	rems := eng.TakeReminders(ctx)
	if len(rems) != 2 {
		t.Fatalf("reminders = %+v, want 2 (queued from-main + wt-pwd, main-once not refired)", rems)
	}
	if rems[0].Text != "from-main" {
		t.Fatalf("rems[0] = %+v", rems[0])
	}
	realWT, _ := filepath.EvalSymlinks(wtDir)
	if rems[1].RuleID != "wt-pwd" || !strings.Contains(rems[1].Text, filepath.Base(realWT)) {
		t.Fatalf("rems[1] = %+v, want pwd in %s", rems[1], realWT)
	}

	// Rebind 回主仓库：wt-pwd 规则消失
	eng.Rebind(mainDir, mainDir)
	if eng.RulesFor(UserPromptSubmit) != 1 {
		t.Fatalf("RulesFor after returning to main = %d, want 1", eng.RulesFor(UserPromptSubmit))
	}
}

func TestEngineBackgroundAppStartKeepsOriginalCwdAcrossRebind(t *testing.T) {
	mainDir := t.TempDir()
	wtDir := filepath.Join(mainDir, ".eicode", "worktrees", "wt-bg")
	if err := os.MkdirAll(filepath.Join(mainDir, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtDir, ".eicode"), 0o755); err != nil {
		t.Fatal(err)
	}
	mainYAML := `
hooks:
  - id: slow-app-start
    event: app_start
    action:
      - type: command
        command: "sleep 0.15 && pwd"
        inject: true
`
	if err := os.WriteFile(filepath.Join(mainDir, ".eicode", "hooks.yaml"), []byte(mainYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := New(mainDir, Paths{Project: filepath.Join(mainDir, ".eicode", "hooks.yaml")}, Options{
		Trusted: func() bool { return true },
	})
	ctx := context.Background()

	// 触发后台 app_start 后立即 Rebind 到 Worktree，后台命令仍必须在主仓库目录执行
	eng.Fire(ctx, AppStart, Context{"cwd": mainDir})
	eng.Rebind(wtDir, wtDir)

	rems := eng.TakeReminders(ctx)
	if len(rems) != 1 || rems[0].RuleID != "slow-app-start" {
		t.Fatalf("expected 1 reminder from slow-app-start, got %+v", rems)
	}
	realMain, _ := filepath.EvalSymlinks(mainDir)
	gotPwd := strings.TrimSpace(rems[0].Text)
	if gotPwd != realMain {
		t.Fatalf("background app_start ran in %q, want original main dir %q", gotPwd, realMain)
	}
}

