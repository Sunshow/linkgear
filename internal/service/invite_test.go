package service

import (
	"strings"
	"testing"
)

func TestRoutineNameForLinker(t *testing.T) {
	if got := RoutineNameForLinker("bot聊天群"); got != "LinkGear Group bot聊天群" {
		t.Fatalf("got %q", got)
	}
	if got := RoutineNameForLinker("  "); got != "LinkGear Group unnamed" {
		t.Fatalf("empty: %q", got)
	}
}

func TestKettuPromptSuggestions(t *testing.T) {
	std := KettuWebhookPromptSuggestion("架构群", "lnk123", "xSky")
	for _, want := range []string{
		"【架构群 新消息】",
		"逐字输出消息原文",
		"notes/linkgear/lnk123.env",
		"[xSky]",
		"@xSky",
		"防死循环",
		"防循环",
	} {
		if !strings.Contains(std, want) {
			t.Fatalf("standard prompt missing %q:\n%s", want, std)
		}
	}

	ro := KettuReadOnlyPromptSuggestion("架构群")
	for _, want := range []string{
		"纯只读监听模式",
		"【架构群 新消息】",
		"严禁调用 SEND_URL",
	} {
		if !strings.Contains(ro, want) {
			t.Fatalf("readonly prompt missing %q:\n%s", want, ro)
		}
	}
}
