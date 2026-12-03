package perm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestEngineRebindSandboxTrustAndReadOnlyRoots(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "repo")
	wtDir := filepath.Join(mainDir, ".eicode", "worktrees", "feat-a")
	roDir := filepath.Join(base, "ro-spill")
	trustFile := filepath.Join(base, "trusted")
	isoTmp := filepath.Join(base, "sandbox-tmp")
	for _, d := range []string{filepath.Join(wtDir, ".eicode"), roDir, isoTmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", isoTmp)
	if err := os.WriteFile(trustFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Worktree 内的项目规则：允许 bash echo *
	wtRule := "rules:\n  - tool: bash\n    pattern: \"echo *\"\n    effect: allow\n"
	if err := os.WriteFile(filepath.Join(wtDir, ".eicode", "permissions.yaml"), []byte(wtRule), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := New(mainDir, Paths{
		Project: filepath.Join(mainDir, ".eicode", "permissions.yaml"),
		Local:   filepath.Join(mainDir, ".eicode", "permissions.local.yaml"),
		Trust:   trustFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.AddReadOnlyRoot(roDir)

	// 重绑到 Worktree（继承主仓库 /trust）
	if err := eng.Rebind(wtDir, wtDir, true); err != nil {
		t.Fatalf("Rebind(wt): %v", err)
	}
	if eng.Cwd() != wtDir || !eng.Trusted() {
		t.Fatalf("Cwd=%q Trusted=%v", eng.Cwd(), eng.Trusted())
	}

	// 1. 沙箱收紧到 Worktree：禁止写主仓库文件，允许写 Worktree 内文件
	mainFileArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(mainDir, "README.md")})
	if d := eng.Evaluate(ModeDefault, "write", mainFileArgs); d.Kind != KindDeny || d.RuleID != "sandbox.outside" {
		t.Fatalf("write to main repo should be denied by sandbox, got %+v", d)
	}
	wtFileArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(wtDir, "note.txt")})
	if d := eng.Evaluate(ModeDefault, "write", wtFileArgs); d.Kind != KindAllow {
		t.Fatalf("write inside worktree should be allowed, got %+v", d)
	}

	// 2. readOnlyRoots 重绑后保留
	roArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(roDir, "spill.txt")})
	if d := eng.Evaluate(ModeDefault, "read", roArgs); d.Kind != KindAllow {
		t.Fatalf("read in readOnlyRoot should remain allowed, got %+v", d)
	}
	if d := eng.Evaluate(ModeDefault, "write", roArgs); d.Kind != KindDeny || d.RuleID != "sandbox.outside" {
		t.Fatalf("write in readOnlyRoot should be denied, got %+v", d)
	}

	// 3. Worktree 内规则因继承主仓库 /trust 而生效
	echoArgs, _ := json.Marshal(map[string]string{"command": "echo hi"})
	if d := eng.Evaluate(ModeDefault, "bash", echoArgs); d.Kind != KindAllow || d.RuleID != "rule.allow.project" {
		t.Fatalf("worktree project allow rule should take effect, got %+v", d)
	}

	// 4. 退出切回主仓库后，主仓库写恢复，Worktree 规则不再生效
	if err := eng.Rebind(mainDir, mainDir, true); err != nil {
		t.Fatalf("Rebind(main): %v", err)
	}
	if d := eng.Evaluate(ModeDefault, "write", mainFileArgs); d.Kind != KindAllow {
		t.Fatalf("write to main repo after restore = %+v", d)
	}
	if d := eng.Evaluate(ModeDefault, "bash", echoArgs); d.Kind != KindAsk {
		t.Fatalf("worktree rule should not persist after returning to main, got %+v", d)
	}
}

func TestWorktreeToolsPermissionBaseline(t *testing.T) {
	dir := t.TempDir()
	userFile := filepath.Join(t.TempDir(), "user.yaml")
	eng, err := New(dir, Paths{User: userFile})
	if err != nil {
		t.Fatal(err)
	}

	enterArgs := json.RawMessage(`{"name":"feat-a"}`)
	exitArgs := json.RawMessage(`{"action":"remove"}`)

	// Plan 模式：两个工具均拒绝
	for _, tc := range []struct {
		name string
		args json.RawMessage
	}{
		{"enter_worktree", enterArgs},
		{"exit_worktree", exitArgs},
	} {
		if d := eng.Evaluate(ModePlan, tc.name, tc.args); d.Kind != KindDeny || d.RuleID != "mode.plan.deny" {
			t.Errorf("plan %s = %+v, want deny", tc.name, d)
		}
		if d := eng.Evaluate(ModeDefault, tc.name, tc.args); d.Kind != KindAsk || d.Options != OptionsOnceOnly {
			t.Errorf("default %s = %+v, want ask(OptionsOnceOnly)", tc.name, d)
		}
		if d := eng.Evaluate(ModeStrict, tc.name, tc.args); d.Kind != KindAsk || d.Options != OptionsOnceOnly {
			t.Errorf("strict %s = %+v, want ask(OptionsOnceOnly)", tc.name, d)
		}
		if d := eng.Evaluate(ModeYolo, tc.name, tc.args); d.Kind != KindAllow {
			t.Errorf("yolo %s = %+v, want allow", tc.name, d)
		}
	}

	// 规则覆盖（user allow）
	if err := os.WriteFile(userFile, []byte("rules:\n  - tool: enter_worktree\n    pattern: \"*\"\n    effect: allow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := eng.Reload(); err != nil {
		t.Fatal(err)
	}
	if d := eng.Evaluate(ModeDefault, "enter_worktree", json.RawMessage(`{}`)); d.Kind != KindAllow {
		t.Fatalf("user allow rule for enter_worktree = %+v, want allow", d)
	}
}
