package llm

import (
	"encoding/json"
	"testing"
)

func TestWithPrefixAfterEnv(t *testing.T) {
	env := Message{Role: RoleUser, Origin: OriginEnv, Blocks: []Block{{Kind: BlockText, Text: "env"}}}
	hist := []Message{env, {Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "hi"}}}}
	prefix := []Message{{Role: RoleUser, Origin: OriginContext, Blocks: []Block{{Kind: BlockText, Text: "ctx"}}}}

	out := WithPrefix(prefix, hist)
	if len(out) != 3 {
		t.Fatalf("len = %d", len(out))
	}
	if out[0].Text() != "env" || out[1].Text() != "ctx" || out[2].Text() != "hi" {
		t.Fatalf("顺序应为 env → prefix → history: %q %q %q", out[0].Text(), out[1].Text(), out[2].Text())
	}
	// 入参不被修改
	if len(hist) != 2 || hist[1].Text() != "hi" {
		t.Fatalf("入参历史被修改: %+v", hist)
	}
	if len(prefix) != 1 {
		t.Fatalf("入参前缀被修改: %+v", prefix)
	}
}

func TestWithPrefixNoEnvGoesFirst(t *testing.T) {
	hist := []Message{{Role: RoleUser, Blocks: []Block{{Kind: BlockText, Text: "hi"}}}}
	prefix := []Message{{Role: RoleUser, Origin: OriginContext, Blocks: []Block{{Kind: BlockText, Text: "ctx"}}}}
	out := WithPrefix(prefix, hist)
	if out[0].Text() != "ctx" || out[1].Text() != "hi" {
		t.Fatalf("无 env 时前缀应在最前: %q %q", out[0].Text(), out[1].Text())
	}
}

func TestWithPrefixEmptyReturnsSameSlice(t *testing.T) {
	hist := []Message{{Role: RoleUser}}
	if got := WithPrefix(nil, hist); &got[0] != &hist[0] {
		t.Fatal("空前缀应原样返回历史切片")
	}
}

// 适配器必须把 Prefix 真正送到线上:三家都经 WithPrefix,这里用一个共用的断言防止回归。
func TestPrefixOriginEncodesAsUserMessage(t *testing.T) {
	m := Message{Role: RoleUser, Origin: OriginContext, Blocks: []Block{{Kind: BlockText, Text: "ctx"}}}
	raw, _ := json.Marshal(m)
	var back struct {
		Origin string `json:"origin"`
		Role   string `json:"role"`
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Origin != "context" || back.Role != "user" {
		t.Fatalf("context 消息应为 user 角色 + origin=context: %+v", back)
	}
}
