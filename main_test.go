package main

import (
	"testing"

	agent2 "agent/agent"
)

func TestParseCLIAskAnswer(t *testing.T) {
	qSingle := agent2.UserQuestion{
		Question: "你想吃哪一个？",
		Options:  []string{"西红柿鸡蛋面", "黄焖鸡米饭", "牛油果三明治"},
	}

	if got := parseCLIAskAnswer("", qSingle); got != "西红柿鸡蛋面" {
		t.Fatalf("empty input should pick first option, got %q", got)
	}
	if got := parseCLIAskAnswer("2\r\n", qSingle); got != "黄焖鸡米饭" {
		t.Fatalf("expected option 2, got %q", got)
	}
	if got := parseCLIAskAnswer("99", qSingle); got != "99" {
		t.Fatalf("out-of-range index should fall back to literal text, got %q", got)
	}
	if got := parseCLIAskAnswer("牛肉拉面", qSingle); got != "牛肉拉面" {
		t.Fatalf("expected custom answer, got %q", got)
	}

	qMulti := agent2.UserQuestion{
		Question:    "需要哪些配料？",
		Options:     []string{"香菜", "葱花", "辣椒"},
		MultiSelect: true,
	}
	if got := parseCLIAskAnswer("1, 3，1 蒜末", qMulti); got != "香菜、辣椒、蒜末" {
		t.Fatalf("unexpected multi-select result: %q", got)
	}

	qNoOpts := agent2.UserQuestion{Question: "补充说明"}
	if got := parseCLIAskAnswer("   ", qNoOpts); got != "已跳过" {
		t.Fatalf("expected skip fallback when no options, got %q", got)
	}
}
