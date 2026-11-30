package prompts

import "testing"

func TestParseSessionSummary(t *testing.T) {
	title, summary := ParseSessionSummary("Title: 修复登录跳转\n\n用户希望登录后回到来源页。已改为读取 redirect 参数。尚未处理外链场景。")
	if title != "修复登录跳转" || summary == "" || summary[0] == '\n' {
		t.Fatalf("解析错误: %q / %q", title, summary)
	}
	// 容忍围栏与无前缀
	title2, _ := ParseSessionSummary("```\nTitle: X\n\n摘要\n```")
	if title2 != "X" {
		t.Fatalf("围栏应被剥离: %q", title2)
	}
	title3, sum3 := ParseSessionSummary("只有一段摘要没有标题")
	if title3 != "" || sum3 == "" {
		t.Fatalf("无前缀应把全文当摘要: %q %q", title3, sum3)
	}
}
