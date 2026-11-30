package tui

import (
	"strings"
	"testing"

	"eicode/internal/perm"
	"eicode/internal/store"
)

type fakeContext struct {
	hasProject bool
	enabled    bool
	cleared    []string
	toggles    []bool
}

func (f *fakeContext) NewSession()                  {}
func (f *fakeContext) HasProjectInstructions() bool { return f.hasProject }
func (f *fakeContext) MemoryEnabled() bool          { return f.enabled }
func (f *fakeContext) MemoryReport() string         { return "report" }
func (f *fakeContext) MemorySetEnabled(on bool) error {
	f.toggles = append(f.toggles, on)
	f.enabled = on
	return nil
}
func (f *fakeContext) MemoryClearTarget(scope string) (string, error) { return scope + "/memory", nil }
func (f *fakeContext) MemoryClear(scope string) (string, error) {
	f.cleared = append(f.cleared, scope)
	return scope + " cleared", nil
}

func newTrustTestApp(t *testing.T, trusted bool, hasProjectFile bool) (*ChatApp, *perm.Engine) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	proj := t.TempDir()
	engine, err := perm.New(proj, perm.Paths{
		User:    proj + "/permissions.yaml",
		Project: proj + "/.eicode/permissions.yaml",
		Local:   proj + "/.eicode/permissions.local.yaml",
		Trust:   proj + "/.eicode/trusted",
	})
	if err != nil {
		t.Fatal(err)
	}
	if trusted {
		if err := engine.Trust(); err != nil {
			t.Fatal(err)
		}
	}
	session, err := store.Open(t.TempDir(), "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	c := New(nil, session, engine, 0)
	c.SetContext(&fakeContext{hasProject: hasProjectFile, enabled: true})
	return c, engine
}

// 未信任 + 有项目级 AGENTS.md:启动提示一次,等待 t/s;跳过后本次运行不再重弹。
func TestStartupTrustPromptPendingThenSkip(t *testing.T) {
	c, _ := newTrustTestApp(t, false, true)
	c.startupTrustPrompt()
	if !c.pendingTrust {
		t.Fatal("应处于待信任状态")
	}
	if !strings.Contains(c.status.Get(), "t 信任") {
		t.Fatalf("状态行应提示按键: %q", c.status.Get())
	}
	if c.handleTrustKey('x') {
		t.Fatal("无关按键不应被消费")
	}
	if !c.pendingTrust {
		t.Fatal("无关按键不应改变状态")
	}
	if !c.handleTrustKey('s') {
		t.Fatal("s 应消费为跳过")
	}
	if c.pendingTrust || !c.trustSkipped {
		t.Fatal("跳过后应清除待处理并记为已跳过")
	}
	c.startupTrustPrompt() // 再次调用(模拟 /new 或重入)不重弹
	if c.pendingTrust {
		t.Fatal("已跳过后不应重弹")
	}
}

// 待信任时按 t 走 /trust:落信任标记,项目级指令下一请求生效。
func TestStartupTrustPromptTrustKey(t *testing.T) {
	c, engine := newTrustTestApp(t, false, true)
	c.startupTrustPrompt()
	if !c.handleTrustKey('t') {
		t.Fatal("t 应消费为信任")
	}
	if c.pendingTrust {
		t.Fatal("信任后应清除待处理")
	}
	if !engine.Trusted() {
		t.Fatal("引擎应已信任")
	}
}

// 已信任或无项目级文件:不提示。
func TestStartupTrustPromptNotNeeded(t *testing.T) {
	c, _ := newTrustTestApp(t, true, true)
	c.startupTrustPrompt()
	if c.pendingTrust {
		t.Fatal("已信任不应提示")
	}
	c2, _ := newTrustTestApp(t, false, false)
	c2.startupTrustPrompt()
	if c2.pendingTrust {
		t.Fatal("无项目级文件不应提示")
	}
	// 未装配上下文来源也不提示
	c3, _ := newTrustTestApp(t, false, true)
	c3.SetContext(nil)
	c3.startupTrustPrompt()
	if c3.pendingTrust {
		t.Fatal("未装配上下文来源不应提示")
	}
}

// 待信任时输入框非空:按键不作为快捷键(不打断正在输入的内容)。
func TestTrustKeyIgnoredWhileTyping(t *testing.T) {
	c, _ := newTrustTestApp(t, false, true)
	c.startupTrustPrompt()
	c.editor.InsertText("draft")
	if c.handleTrustKey('s') {
		t.Fatal("输入非空时不应消费 s")
	}
	if !c.pendingTrust {
		t.Fatal("状态不应改变")
	}
}

// /memory:报告后等待单键;关闭立即生效;清空需二次确认;Esc 取消。
func TestMemoryCommandKeys(t *testing.T) {
	c, _ := newTrustTestApp(t, true, false)
	fc := &fakeContext{enabled: true}
	c.SetContext(fc)
	c.command("/memory")
	if !c.pendingMemory {
		t.Fatal("/memory 后应等待单键")
	}
	// f = off
	c.handleMemoryKey('f')
	if fc.enabled || len(fc.toggles) != 1 || fc.toggles[0] {
		t.Fatalf("f 应关闭记忆: %+v", fc)
	}
	// 输入非空时不消费
	c.command("/memory")
	c.editor.InsertText("x")
	if c.handleMemoryKey('o') {
		t.Fatal("输入非空时不应消费")
	}
	c.editor.Clear()
	// 清空需二次确认
	c.handleMemoryKey('c')
	if len(fc.cleared) != 0 || c.confirmClear != "project" {
		t.Fatalf("首次 c 应进入确认: cleared=%v confirm=%q", fc.cleared, c.confirmClear)
	}
	c.handleMemoryKey('c')
	if len(fc.cleared) != 1 || fc.cleared[0] != "project" || c.confirmClear != "" {
		t.Fatalf("二次 c 应执行清空: cleared=%v", fc.cleared)
	}
	// 中途换键取消确认
	c.command("/memory")
	c.handleMemoryKey('u')
	c.handleMemoryKey('a')
	if len(fc.cleared) != 1 || c.confirmClear != "all" {
		t.Fatalf("换键应取消旧确认并进入新确认(不执行清空): cleared=%v confirm=%q", fc.cleared, c.confirmClear)
	}
	c.handleMemoryKey(27) // Esc
	if c.confirmClear != "" || c.pendingMemory {
		t.Fatal("Esc 应取消")
	}
	// o = on
	c.command("/memory")
	c.handleMemoryKey('o')
	if !fc.enabled {
		t.Fatal("o 应开启")
	}
}
