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

func TestStoreRejectsSymlinkDirectories(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope Scope
		base  bool
	}{
		{"user-memory", ScopeUser, false},
		{"user-data", ScopeUser, true},
		{"project-memory", ScopeProject, false},
		{"project-dot-eicode", ScopeProject, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(filepath.Join(t.TempDir(), ".eicode"), t.TempDir())
			link, target := s.Dir(tc.scope), t.TempDir()
			outside := target
			if tc.base {
				link = filepath.Dir(link)
				outside = filepath.Join(target, "memory")
			}
			ty := TypeUser
			if tc.scope == ScopeProject {
				ty = TypeProject
			}
			fixture := Note{Name: "outside", Type: ty, Description: "d", Body: "outside body"}.Render()
			writeMemoryFixture(t, filepath.Join(outside, "outside.md"), fixture)
			writeMemoryFixture(t, filepath.Join(outside, IndexName), []byte("outside index"))
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if notes, problems := s.Notes(tc.scope); len(notes) != 0 || len(problems) == 0 {
				t.Fatalf("notes=%v problems=%v", notes, problems)
			}
			if _, err := s.ReadByName(tc.scope, "outside"); err == nil {
				t.Fatal("ReadByName opened a symlink directory")
			}
			if v := s.Version(tc.scope); v != 0 {
				t.Fatalf("Version returned %d for symlink directory", v)
			}
			if err := s.RebuildIndex(tc.scope); err == nil {
				t.Fatal("RebuildIndex opened a symlink directory")
			}
			if err := s.Clear(tc.scope); err == nil {
				t.Fatal("Clear opened a symlink directory")
			}
			expected := map[Scope]uint64{tc.scope: 1}
			if n, _, err := s.Apply(expected, []Change{{Op: "add", Type: ty, Name: "new-note", Description: "d", Body: "b"}}); n != 0 || err == nil {
				t.Fatalf("Apply returned n=%d err=%v", n, err)
			}
			checkMemoryFixture(t, filepath.Join(outside, "outside.md"), fixture)
			checkMemoryFixture(t, filepath.Join(outside, IndexName), []byte("outside index"))
			if _, err := os.Lstat(filepath.Join(outside, "new-note.md")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("outside write: %v", err)
			}
		})
	}
}

func TestClearOnlyRemovesScopedNotes(t *testing.T) {
	s := newStore(t)
	dir := s.Dir(ScopeProject)
	files := map[string][]byte{
		"mine.md":       Note{Name: "mine", Type: TypeProject, Body: "project fact"}.Render(),
		"docs.md":       Note{Name: "docs", Type: TypeReference, Body: "reference"}.Render(),
		IndexName:       []byte("derived index"),
		"wrong-type.md": Note{Name: "wrong-type", Type: TypeUser, Body: "user only"}.Render(),
		"wrong-name.md": Note{Name: "other-name", Type: TypeProject, Body: "mismatched"}.Render(),
		"Upper.md":      Note{Name: "upper", Type: TypeProject, Body: "invalid file name"}.Render(),
		"plain.md":      []byte("unrelated markdown"),
		"bad-end.md":    []byte("---\nname: bad-end\ntype: project\n---not-a-delimiter\nbody\n"),
		".gitkeep":      nil,
		"unrelated.txt": []byte("unrelated data"),
	}
	for name, raw := range files {
		writeMemoryFixture(t, filepath.Join(dir, name), raw)
	}
	nested := filepath.Join("nested.md", "nested-note.md")
	files[nested] = Note{Name: "nested-note", Type: TypeProject, Body: "not a direct child"}.Render()
	writeMemoryFixture(t, filepath.Join(dir, nested), files[nested])

	notes, problems := s.Notes(ScopeProject)
	if len(notes) != 2 || notes[0].Name != "docs" || notes[1].Name != "mine" || len(problems) != 5 {
		t.Fatalf("notes=%v problems=%v", notes, problems)
	}
	got, err := s.ReadByName(ScopeProject, "mine")
	if err != nil || got.Scope != ScopeProject || got.Type != TypeProject || got.Path != filepath.Join(dir, "mine.md") {
		t.Fatalf("note=%v err=%v", got, err)
	}
	for _, name := range []string{"wrong-type", "wrong-name", "upper", "plain", "bad-end", "nested", "memory"} {
		if note, err := s.ReadByName(ScopeProject, name); err == nil {
			t.Fatalf("accepted %q: %v", name, note)
		}
	}
	if err := s.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := s.Clear(ScopeProject); err != nil {
		t.Fatal(err)
	}
	for name, raw := range files {
		path := filepath.Join(dir, name)
		switch name {
		case "docs.md", "mine.md", IndexName:
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s survived clear: %v", name, err)
			}
		default:
			checkMemoryFixture(t, path, raw)
		}
	}
}

func TestStoreLeavesSymlinkEntriesIntact(t *testing.T) {
	s := newStore(t)
	dir := s.Dir(ScopeProject)
	outside := filepath.Join(t.TempDir(), "linked.md")
	fixture := Note{Name: "linked", Type: TypeProject, Body: "outside body"}.Render()
	writeMemoryFixture(t, outside, fixture)
	inside := filepath.Join("nested", "inside.md")
	writeMemoryFixture(t, filepath.Join(dir, inside), Note{Name: "inside", Type: TypeProject, Body: "nested body"}.Render())
	links := map[string]string{"linked.md": outside, "inside.md": inside, "dangling.md": "missing.md", IndexName: outside}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if notes, problems := s.Notes(ScopeProject); len(notes) != 0 || len(problems) != 3 {
		t.Fatalf("notes=%v problems=%v", notes, problems)
	}
	for _, name := range []string{"linked", "inside", "dangling"} {
		if note, err := s.ReadByName(ScopeProject, name); err == nil {
			t.Fatalf("read symlink %q: %v", name, note)
		}
	}
	if err := s.RebuildIndex(ScopeProject); err == nil {
		t.Fatal("rebuilt a symlink index")
	}
	expected := map[Scope]uint64{ScopeProject: s.Version(ScopeProject)}
	n, skipped, err := s.Apply(expected, []Change{
		{Op: "update", Type: TypeProject, Name: "linked", Description: "d", Body: "b"},
		{Op: "delete", Type: TypeProject, Name: "inside", Reason: "fixture"},
		{Op: "add", Type: TypeProject, Name: "dangling", Description: "d", Body: "b"},
		{Op: "add", Type: TypeProject, Name: "good", Description: "d", Body: "b"},
	})
	if n != 1 || len(skipped) != 3 || err != nil {
		t.Fatalf("n=%d skipped=%v err=%v", n, skipped, err)
	}
	if err := s.Clear(ScopeProject); err != nil {
		t.Fatal(err)
	}
	for name, target := range links {
		if got, err := os.Readlink(filepath.Join(dir, name)); err != nil || got != target {
			t.Errorf("link %q changed: target=%q err=%v", name, got, err)
		}
	}
	checkMemoryFixture(t, outside, fixture)
}

func TestApplyRequiresEveryTouchedScopeVersion(t *testing.T) {
	s := newStore(t)
	expected := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
	changes := []Change{
		{Op: "add", Type: TypeUser, Name: "user", Description: "d", Body: "b"},
		{Op: "add", Type: TypeProject, Name: "project", Description: "d", Body: "b"},
	}
	for _, projectVersion := range []uint64{0, expected[ScopeUser]} {
		if projectVersion != 0 {
			expected[ScopeProject] = projectVersion
		}
		if n, _, err := s.Apply(expected, changes); n != 0 || !errors.Is(err, ErrStale) {
			t.Fatalf("project version %d: n=%d err=%v", projectVersion, n, err)
		}
	}
	for _, sc := range []Scope{ScopeProject, ScopeUser} {
		if _, err := os.Lstat(s.Dir(sc)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Apply created %s scope: %v", sc, err)
		}
	}
}

func TestApplyRequiresMatchingTypeForUpdateAndDelete(t *testing.T) {
	s := newStore(t)
	for _, tc := range []struct {
		scope Scope
		ty    Type
	}{
		{ScopeProject, TypeProject}, {ScopeUser, TypeUser},
	} {
		writeMemoryFixture(t, filepath.Join(s.Dir(tc.scope), "duplicate.md"), Note{Name: "duplicate", Type: tc.ty, Body: "old"}.Render())
	}
	expected := map[Scope]uint64{ScopeUser: s.Version(ScopeUser), ScopeProject: s.Version(ScopeProject)}
	n, skipped, err := s.Apply(expected, []Change{
		{Op: "delete", Name: "duplicate", Reason: "outdated"},
		{Op: "delete", Type: TypeProject, Name: "duplicate", Reason: "outdated"},
	})
	if n != 0 || len(skipped) != 1 || err != nil {
		t.Fatalf("untyped delete: n=%d skipped=%v err=%v", n, skipped, err)
	}
	n, skipped, err = s.Apply(expected, []Change{
		{Op: "update", Type: TypeFeedback, Name: "duplicate", Description: "d", Body: "overwrite"},
		{Op: "delete", Type: TypeReference, Name: "duplicate", Reason: "outdated"},
		{Op: "delete", Type: TypeProject, Name: "duplicate", Reason: "outdated"},
	})
	if n != 1 || len(skipped) != 2 || err != nil {
		t.Fatalf("typed changes: n=%d skipped=%v err=%v", n, skipped, err)
	}
	if _, err := s.ReadByName(ScopeProject, "duplicate"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("project note survived: %v", err)
	}
	if got, err := s.ReadByName(ScopeUser, "duplicate"); err != nil || got.Body != "old" || got.Type != TypeUser {
		t.Fatalf("user note changed: note=%v err=%v", got, err)
	}
}

func TestApplyDetectsDiskEditsDuringExtraction(t *testing.T) {
	for _, viaStore := range []bool{false, true} {
		name := "manual"
		if viaStore {
			name = "second-store"
		}
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			path := filepath.Join(s.Dir(ScopeUser), "note.md")
			note := Note{Name: "note", Type: TypeUser, Description: "d", Body: "old"}
			writeMemoryFixture(t, path, note.Render())
			expected := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
			note.Body = "new"
			if viaStore {
				other := New(s.userDir, s.projDir)
				n, skipped, err := other.Apply(map[Scope]uint64{ScopeUser: other.Version(ScopeUser)}, []Change{
					{Op: "update", Type: note.Type, Name: note.Name, Description: note.Description, Body: note.Body},
				})
				if n != 1 || len(skipped) != 0 || err != nil {
					t.Fatalf("second store: n=%d skipped=%v err=%v", n, skipped, err)
				}
			} else {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				writeMemoryFixture(t, path, note.Render())
				if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			n, _, err := s.Apply(expected, []Change{{Op: "delete", Type: TypeUser, Name: "note", Reason: "outdated"}})
			if n != 0 || !errors.Is(err, ErrStale) {
				t.Fatalf("n=%d err=%v", n, err)
			}
			checkMemoryFixture(t, path, note.Render())
		})
	}
}

func TestApplyRespectsExternalDisable(t *testing.T) {
	s := newStore(t)
	expected := map[Scope]uint64{ScopeUser: s.Version(ScopeUser)}
	writeMemoryFixture(t, s.SettingsPath(), []byte("enabled: false\n"))
	n, _, err := s.Apply(expected, []Change{{Op: "add", Type: TypeUser, Name: "note", Description: "d", Body: "b"}})
	if n != 0 || !errors.Is(err, ErrDisabled) {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func writeMemoryFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func checkMemoryFixture(t *testing.T, path string, want []byte) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != string(want) {
		t.Fatalf("%s: got %q err=%v, want %q", path, got, err, want)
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
