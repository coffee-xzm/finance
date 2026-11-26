package pipeline

import (
	"encoding/json"
	"testing"
)

// TestMissingAttachmentSlots 钉住「补图」的判据：**按每一格**判断，
// 不能"只要有一张图就跳过"（那会让"只有付款记录、缺发票/订单截图"的行永远补不上）。
func TestMissingAttachmentSlots(t *testing.T) {
	slots := []string{"发票", "订单截图", "付款记录", ""}

	// 只有付款记录 → 发票、订单截图都要补
	fields := map[string]json.RawMessage{
		"付款记录": json.RawMessage(`[{"file_token":"tok1","name":"a.jpg"}]`),
		"发票":   json.RawMessage(`[]`),
		"订单截图": nil,
	}
	got := missingAttachmentSlots(fields, slots)
	if len(got) != 2 || got[0] != "发票" || got[1] != "订单截图" {
		t.Errorf("缺格 = %v，期望 [发票 订单截图]", got)
	}

	// 全都有 → 不缺
	all := map[string]json.RawMessage{
		"发票":   json.RawMessage(`[{"file_token":"a"}]`),
		"订单截图": json.RawMessage(`[{"file_token":"b"}]`),
		"付款记录": json.RawMessage(`[{"file_token":"c"}]`),
	}
	if got := missingAttachmentSlots(all, slots); len(got) != 0 {
		t.Errorf("附件齐全时不应缺格，实际 %v", got)
	}
}

// TestHasAttachments 待写字段的"这一格有没有图"判断（[]map[string]string 形态）。
func TestHasAttachments(t *testing.T) {
	if hasAttachments(nil) || hasAttachments([]map[string]string{}) || hasAttachments([]any{}) {
		t.Error("空值应判定为没有附件")
	}
	if !hasAttachments([]map[string]string{{"file_token": "t"}}) {
		t.Error("有 file_token 应判定为有附件")
	}
}
