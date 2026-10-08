package pipeline

import (
	"context"
	"encoding/json"
	"testing"
)

// TestLooksLikeApplySerial 锁住"什么才算申请编号"：
// 纯数字编号（本租户 12 位）才算；按钮文案、空串、带字母的都不算。
func TestLooksLikeApplySerial(t *testing.T) {
	yes := []string{"202609300002", "202608140001", "123456789012", "12345678901234567890"}
	for _, s := range yes {
		if !looksLikeApplySerial(s) {
			t.Errorf("%q 应判为申请编号", s)
		}
	}
	no := []string{"", "查看采购审批", "查看申请单", "20260930000", "12345678901", "123456789012345678901",
		"20260930000A", "2026-09-30", "ou_abc"}
	for _, s := range no {
		if looksLikeApplySerial(s) {
			t.Errorf("%q 不该判为申请编号", s)
		}
	}
}

// TestLinkInstanceCode 锁住"从链接里取实例 code"的两种真实写法。
//
// ★ 事故背景：流水行/采购申请表的链接文本被写成"查看采购审批"，
// 下游把它当编号用 → 文案相同的行互相命中。所以身份只能从链接的 instanceId 取。
func TestLinkInstanceCode(t *testing.T) {
	// 新写法（代建流水行）：path 里 URL 编码的 instanceId=实例 code
	newStyle := json.RawMessage(`{"link":"https://applink.feishu.cn/client/mini_program/open?mode=appCenter&appId=cli_x&path=pc%2Fpages%2Fin-process%2Findex%3FinstanceId%3DF1AC777F-1636-43DA-93CB-6B133929B139","text":"查看采购审批"}`)
	if got := linkInstanceCode(newStyle); got != "F1AC777F-1636-43DA-93CB-6B133929B139" {
		t.Errorf("新写法应取出实例 code，实际 %q", got)
	}
	// 旧写法：instanceId 是**数字内部 ID**，不是实例 code → 必须取不到
	oldStyle := json.RawMessage(`{"link":"https://applink.feishu.cn/client/mini_program/open?appId=cli_x&mode=appCenter&path_pc=pc/pages/in-process/index?instanceId=7686882504268319676&source=bitable","text":"202609180001"}`)
	if got := linkInstanceCode(oldStyle); got != "" {
		t.Errorf("旧写法的数字 ID 不该当实例 code，实际 %q", got)
	}
	// 文本字段 / 空值 / 数组形态
	if got := linkInstanceCode(json.RawMessage(`"202609300002"`)); got != "" {
		t.Errorf("纯文本字段不该取出实例 code，实际 %q", got)
	}
	if got := linkInstanceCode(nil); got != "" {
		t.Errorf("空字段应返回空，实际 %q", got)
	}
	arr := json.RawMessage(`[{"link":"https://x?instanceId%3DAB12CD34-1111-2222-3333-444455556666","text":"查看"}]`)
	if got := linkInstanceCode(arr); got != "AB12CD34-1111-2222-3333-444455556666" {
		t.Errorf("数组形态应取出实例 code，实际 %q", got)
	}
}

// TestApplySerialResolverRejectsLabel 锁住"护栏"：拿不到真编号时，
// 绝不能把按钮文案当编号返回（历史事故就是这么串行的）。
//
// client=nil 时无法查实例详情 → 链接文案必须解析成**空串**，而不是 "查看采购审批"。
func TestApplySerialResolverRejectsLabel(t *testing.T) {
	r := newApplySerialResolver(nil)
	ctx := context.Background()

	label := json.RawMessage(`{"link":"https://applink.feishu.cn/x?instanceId%3DF1AC777F-1636-43DA-93CB-6B133929B139","text":"查看采购审批"}`)
	if got := r.serialOfRaw(ctx, label); got != "" {
		t.Errorf("按钮文案不该被当成编号（实际 %q）", got)
	}
	plain := json.RawMessage(`"202609300002"`)
	if got := r.serialOfRaw(ctx, plain); got != "202609300002" {
		t.Errorf("文本就是编号时应直接返回，实际 %q", got)
	}
	// 链接字段但文本写的就是编号 → 直接用，不必查接口
	good := json.RawMessage(`{"link":"https://x?instanceId%3DAB12CD34-1111-2222-3333-444455556666","text":"202609180001"}`)
	if got := r.serialOfRaw(ctx, good); got != "202609180001" {
		t.Errorf("链接文本是编号时应直接返回，实际 %q", got)
	}
}

// TestApplyLinkValue 锁住"写链接字段时文本写编号"（身份列，不是按钮文案）。
func TestApplyLinkValue(t *testing.T) {
	v := applyLinkValue("https://applink/x", "202609300002")
	if v["text"] != "202609300002" || v["link"] != "https://applink/x" {
		t.Errorf("链接字段应写成 {link, text=申请编号}，实际 %v", v)
	}
	if got := applyLinkValue("https://applink/x", "")["text"]; got != "" {
		t.Errorf("没有编号时文本应留空（不要写标签），实际 %q", got)
	}
}
