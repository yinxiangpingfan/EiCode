package memory

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	return New(t.TempDir(), t.TempDir())
}

func TestTypeRoutesToScope(t *testing.T) {
	cases := map[Type]Scope{TypeUser: ScopeUser, TypeFeedback: ScopeUser, TypeProject: ScopeProject, TypeReference: ScopeProject}
	for ty, want := range cases {
		if got, ok := ScopeFor(ty); !ok || got != want {
			t.Fatalf("%s → %q, want %q", ty, got, want)
		}
	}
	if _, ok := ScopeFor("bogus"); ok {
		t.Fatal("未知 type 应拒绝")
	}
}

func TestApplyWritesRoutingAndVersion(t *testing.T) {
	s := newStore(t)
	exp := map[Scope]uint64{ScopeUser: s.Version(ScopeUser), ScopeProject: s.Version(ScopeProject)}
	n, skipped, err := s.Apply(exp, []Change{
		{Op: "add", Type: TypeFeedback, Name: "prefers-any", Description: "用 any 替代 interface{}", Body: "用户要求用 any。"},
		{Op: "add", Type: TypeProject, Name: "pg15", Description: "数据库 PostgreSQL 15", Body: "数据库是 PostgreSQL 15。"},
	})
	if err != nil || n != 2 || len(skipped) != 0 {
		t.Fatalf("n=%d skipped=%v err=%v", n, skipped, err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(ScopeUser), "prefers-any.md")); err != nil {
		t.Fatal("feedback 应落用户级:", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(ScopeProject), "pg15.md")); err != nil {
		t.Fatal("project 应落项目级:", err)
	}
	if s.Version(ScopeUser) == exp[ScopeUser] || s.Version(ScopeProject) == exp[ScopeProject] {
		t.Fatal("写入后版本应递增")
	}
	// 索引已重建
	idx, err := os.ReadFile(filepath.Join(s.Dir(ScopeUser), IndexName))
	if err != nil || !strings.Contains(string(idx), "[prefers-any](prefers-any.md)") {
		t.Fatalf("用户级索引应包含新条目: %v %q", err, idx)
	}
}

func TestApplyRejectsInvalidChangesAtomically(t *testing.T) {
	s := newStore(t)
	exp := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
	_, _, err := s.Apply(exp, []Change{
		{Op: "add", Type: TypeUser, Name: "ok-note", Description: "d", Body: "b"},
		{Op: "add", Type: "bogus", Name: "bad", Description: "d", Body: "b"}, // 不合法 → 整批拒绝
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(s.Dir(ScopeUser), "ok-note.md")); statErr == nil {
		t.Fatal("整批校验失败时不应写入任何条目")
	}
	if s.Version(ScopeUser) != exp[ScopeUser] {
		t.Fatal("拒绝时版本不应变化")
	}
}

func TestApplyStaleWhenClearedMidExtraction(t *testing.T) {
	s := newStore(t)
	exp := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
	if err := s.Clear(ScopeUser); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.Apply(exp, []Change{{Op: "add", Type: TypeUser, Name: "x", Description: "d", Body: "b"}})
	if !errors.Is(err, ErrStale) {
		t.Fatalf("清空后旧版本的结果应作废,got %v", err)
	}
}

func TestApplyRejectsCrossScopeLeak(t *testing.T) {
	s := newStore(t)
	// 项目事实写成 user 类型会被路由到用户级——这是 type 决定路由的设计;
	// 提取器 prompt 负责不把项目事实标成 user;程序层保证的是:project/reference 永不进用户级。
	exp := map[Scope]uint64{ScopeUser: s.Version(ScopeUser), ScopeProject: s.Version(ScopeProject)}
	if _, _, err := s.Apply(exp, []Change{{Op: "add", Type: TypeReference, Name: "docs", Description: "d", Body: "b"}}); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(s.Dir(ScopeUser))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "docs") {
			t.Fatal("reference 不应落用户级")
		}
	}
}

func TestIndexBudgetStopsAtEntryBoundary(t *testing.T) {
	var notes []Note
	for i := 0; i < 300; i++ {
		notes = append(notes, Note{Name: "n" + strings.Repeat("0", 3-len(itoa(i))) + itoa(i), Description: "d", Type: TypeUser})
	}
	body, omitted := Index(notes, MaxIndexLines, MaxIndexBytes)
	if lines := strings.Count(body, "\n"); lines != MaxIndexLines {
		t.Fatalf("应在 %d 行截断,got %d", MaxIndexLines, lines)
	}
	if omitted != 100 {
		t.Fatalf("省略条数 = %d, want 100", omitted)
	}
	// 字节预算先触发
	big := make([]Note, 10)
	for i := range big {
		big[i] = Note{Name: "big" + itoa(i), Description: strings.Repeat("x", 6000), Type: TypeUser}
	}
	body, omitted = Index(big, MaxIndexLines, MaxIndexBytes)
	if len(body) > MaxIndexBytes || omitted != 10-strings.Count(body, "\n") {
		t.Fatalf("字节预算应先触发: len=%d omitted=%d", len(body), omitted)
	}
}

func TestIndexOmittedHintFitsBudget(t *testing.T) {
	// 预算留给省略提示:注入时由 prompts 附加,这里只验证 Index 自身不超。
	// 字节预算先触发:6 条 × ~5 KiB > 25 KiB,至少省略 1 条。
	notes := make([]Note, 6)
	for i := range notes {
		notes[i] = Note{Name: "a" + itoa(i), Description: strings.Repeat("y", 5000), Type: TypeUser}
	}
	body, omitted := Index(notes, MaxIndexLines, MaxIndexBytes)
	if len(body) > MaxIndexBytes || omitted == 0 || omitted != 6-strings.Count(body, "\n") {
		t.Fatalf("len=%d omitted=%d", len(body), omitted)
	}
}

func TestReadByNameRejectsBadNames(t *testing.T) {
	s := newStore(t)
	exp := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
	if _, _, err := s.Apply(exp, []Change{{Op: "add", Type: TypeUser, Name: "good", Description: "d", Body: "body text"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadByName(ScopeUser, "good"); err != nil {
		t.Fatal("应能读取已索引条目:", err)
	}
	for _, bad := range []string{"../memory.yaml", "/etc/passwd", "Good", "", "a/b"} {
		if _, err := s.ReadByName(ScopeUser, bad); err == nil {
			t.Fatalf("name %q 应被拒绝", bad)
		}
	}
	// 另一作用域的条目不可经本作用域读取
	if _, err := s.ReadByName(ScopeProject, "good"); err == nil {
		t.Fatal("项目级作用域不应读到用户级条目")
	}
}

func TestEnabledDefaultAndToggleBumpsVersion(t *testing.T) {
	s := newStore(t)
	if !s.Enabled() {
		t.Fatal("缺省应开启")
	}
	v := s.Version(ScopeUser)
	if err := s.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if s.Enabled() {
		t.Fatal("关闭后应读到关闭")
	}
	if s.Version(ScopeUser) == v {
		t.Fatal("关闭应递增版本(在途提取作废)")
	}
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if !s.Enabled() {
		t.Fatal("重新开启")
	}
}

func TestParseChangesTolerant(t *testing.T) {
	for _, in := range []string{"", "[]", "null", "```json\n[]\n```"} {
		cs, err := ParseChanges(in)
		if err != nil || len(cs) != 0 {
			t.Fatalf("%q → %v %v", in, cs, err)
		}
	}
	cs, err := ParseChanges(`[{"op":"add","type":"user","name":"a","description":"d","body":"b"}]`)
	if err != nil || len(cs) != 1 || cs[0].Type != TypeUser {
		t.Fatalf("合法数组应解析: %v %v", cs, err)
	}
	if _, err := ParseChanges(`{"op":"add"}`); err == nil {
		t.Fatal("非数组应报错")
	}
}

func TestChangeValid(t *testing.T) {
	ok := Change{Op: "add", Type: TypeUser, Name: "a-b", Description: "d", Body: "b"}
	if why := ok.Valid(); why != "" {
		t.Fatalf("合法变更被拒: %s", why)
	}
	bad := []Change{
		{Op: "add", Type: TypeUser, Name: "A", Description: "d", Body: "b"},                                 // 大写
		{Op: "add", Type: TypeUser, Name: "a", Description: "", Body: "b"},                                  // 空 description
		{Op: "add", Type: TypeUser, Name: "a", Description: "d", Body: ""},                                  // 空 body
		{Op: "delete", Name: "a", Reason: ""},                                                               // delete 无依据
		{Op: "nope"},                                                                                        // 未知 op
		{Op: "add", Type: TypeUser, Name: "a", Description: "d", Body: strings.Repeat("x", MaxNoteBytes+1)}, // 超限
	}
	for i, c := range bad {
		if c.Valid() == "" {
			t.Fatalf("bad[%d] 应被拒绝", i)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
