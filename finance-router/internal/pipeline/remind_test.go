package pipeline

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
)

// TestPendingSubmitter 锁住"待提交"的判据：
// 只有在 **START / 提交** 节点上挂着 PENDING 任务才算"等本人提交"；
// 任务挂在审批节点上的是"在审批人手里"，不该催提交人。
func TestPendingSubmitter(t *testing.T) {
	// 典型形态：退回到发起人（createInvoiceDraft 的 rollback_to_start）
	det := &feishu.InstanceDetail{
		StartTime: "1790997691131",
		TaskList: []feishu.TaskItem{
			{Status: "PENDING", NodeName: "提交", UserID: "u_submitter"},
			{Status: "DONE", NodeName: "审批", UserID: "u_approver"},
		},
	}
	who, startMS := PendingSubmitter(det)
	if who != "u_submitter" || startMS != 1790997691131 {
		t.Errorf("待提交判定 = %q/%d", who, startMS)
	}

	// 在审批人手里：只有审批节点的 PENDING → 不算待提交
	det2 := &feishu.InstanceDetail{
		TaskList: []feishu.TaskItem{{Status: "PENDING", NodeName: "审批", UserID: "u_approver"}},
	}
	if who, _ := PendingSubmitter(det2); who != "" {
		t.Errorf("审批中的单子不该算待提交，实际 %q", who)
	}

	// 已结束
	det3 := &feishu.InstanceDetail{TaskList: []feishu.TaskItem{{Status: "APPROVED", NodeName: "审批"}}}
	if who, _ := PendingSubmitter(det3); who != "" {
		t.Errorf("已结束的单子不该算待提交，实际 %q", who)
	}
	if who, _ := PendingSubmitter(nil); who != "" {
		t.Error("nil 详情应返回空")
	}
}

// TestMissingInvoiceAttachments 催提交人时"缺什么"的口径。
func TestMissingInvoiceAttachments(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()

	form := func(ws ...feishu.FormWidget) *feishu.InstanceDetail {
		b, _ := json.Marshal(ws)
		return &feishu.InstanceDetail{Form: string(b)}
	}
	att := func(n int) json.RawMessage {
		urls := make([]string, n)
		for i := range urls {
			urls[i] = "https://example.invalid/a"
		}
		b, _ := json.Marshal(urls)
		return b
	}

	// ① 只有发票 → 缺 订单截图 + 付款记录
	missing, err := missingInvoiceAttachments(cfg, form(
		feishu.FormWidget{Name: "发票", Type: "attachmentV2", Value: att(1)},
	))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(missing, ",") != "订单截图,付款记录" {
		t.Errorf("缺件口径 = %v", missing)
	}

	// ② 三样齐全 → 不缺
	missing, _ = missingInvoiceAttachments(cfg, form(
		feishu.FormWidget{Name: "发票", Type: "attachmentV2", Value: att(1)},
		feishu.FormWidget{Name: "订单截图", Type: "attachmentV2", Value: att(2)},
		feishu.FormWidget{Name: "付款记录", Type: "attachmentV2", Value: att(1)},
	))
	if len(missing) != 0 {
		t.Errorf("齐全时不该缺件: %v", missing)
	}

	// ③ 资金来源=流动资金 → 付款记录不算缺（表单自己的说明）
	missing, _ = missingInvoiceAttachments(cfg, form(
		feishu.FormWidget{Name: "发票", Type: "attachmentV2", Value: att(1)},
		feishu.FormWidget{Name: "订单截图", Type: "attachmentV2", Value: att(1)},
		feishu.FormWidget{Name: "资金来源", Type: "radioV2", Value: json.RawMessage(`"流动资金"`)},
	))
	if len(missing) != 0 {
		t.Errorf("流动资金单不该催付款记录: %v", missing)
	}

	// ④ 老师垫付同理
	missing, _ = missingInvoiceAttachments(cfg, form(
		feishu.FormWidget{Name: "发票", Type: "attachmentV2", Value: att(1)},
		feishu.FormWidget{Name: "订单截图", Type: "attachmentV2", Value: att(1)},
		feishu.FormWidget{Name: "资金来源", Type: "radioV2", Value: json.RawMessage(`"老师垫付"`)},
	))
	if len(missing) != 0 {
		t.Errorf("老师垫付单不该催付款记录: %v", missing)
	}

	// ⑤ 但发票本身缺 → 一定要催
	missing, _ = missingInvoiceAttachments(cfg, form(
		feishu.FormWidget{Name: "资金来源", Type: "radioV2", Value: json.RawMessage(`"流动资金"`)},
	))
	if strings.Join(missing, ",") != "发票,订单截图" {
		t.Errorf("缺发票时必须催: %v", missing)
	}
}

// TestMissingLedgerFields 收支表"缺字段"口径：核心列 + 付款/收款截图。
//
// 特意**不**检查的：发生日期（全表都没填）、科目/项目组（收入行本来就该空）。
func TestMissingLedgerFields(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	F := func(k string) string { return cfg.Field("ledger", k) }

	full := map[string]json.RawMessage{
		F("direction"):    json.RawMessage(`"支出"`),
		F("amount"):       json.RawMessage(`129`),
		F("note"):         json.RawMessage(`[{"text":"pcb滑环","type":"text"}]`),
		F("related_user"): json.RawMessage(`[{"id":"ou_aaa","name":"甲"}]`),
		F("screenshots"):  json.RawMessage(`[{"file_token":"tok1","name":"a.jpg"}]`),
	}
	if got := missingLedgerFields(cfg, full); len(got) != 0 {
		t.Errorf("齐全的行不该报缺: %v", got)
	}

	// 收入行：科目/项目组为空**不算缺**（"类型二选一"）
	income := map[string]json.RawMessage{
		F("direction"):    json.RawMessage(`"收入"`),
		F("amount"):       json.RawMessage(`1868`),
		F("note"):         json.RawMessage(`[{"text":"打印机售卖","type":"text"}]`),
		F("related_user"): json.RawMessage(`[{"id":"ou_aaa","name":"甲"}]`),
		F("screenshots"):  json.RawMessage(`[{"file_token":"tok1","name":"a.jpg"}]`),
	}
	if got := missingLedgerFields(cfg, income); len(got) != 0 {
		t.Errorf("收入行不该因科目/项目组为空报缺: %v", got)
	}

	// 故意空着科目/项目组/发生日期，但核心列 + 截图齐全 → 仍不报缺
	if got := missingLedgerFields(cfg, full); len(got) != 0 {
		t.Errorf("发生日期/科目/项目组不该进必填: %v", got)
	}

	// 逐项缺失
	for _, tc := range []struct {
		key  string
		want string
	}{
		{"direction", "收支方向"},
		{"amount", "金额"},
		{"note", "备注"},
		{"related_user", "关联人"},
		{"screenshots", "付款/收款截图"},
	} {
		m := map[string]json.RawMessage{}
		for k, v := range full {
			m[k] = v
		}
		delete(m, F(tc.key))
		got := missingLedgerFields(cfg, m)
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("缺 %s 时 = %v，want [%s]", tc.key, got, tc.want)
		}
	}

	// 空行 → 全缺（5 项）
	if got := missingLedgerFields(cfg, nil); len(got) != 5 {
		t.Errorf("空行应报 5 项，实际 %v", got)
	}
}

// TestPersonIDOf 人员单元格取 id（多维表格默认给 open_id）。
func TestPersonIDOf(t *testing.T) {
	if got := personIDOf(json.RawMessage(`[{"id":"ou_aaa","name":"甲"}]`)); got != "ou_aaa" {
		t.Errorf("personIDOf = %q", got)
	}
	if got := personIDOf(json.RawMessage(`[{"open_id":"ou_bbb"}]`)); got != "ou_bbb" {
		t.Errorf("只有 open_id 时 = %q", got)
	}
	if got := personIDOf(nil); got != "" {
		t.Errorf("空单元格 = %q", got)
	}
	// 多选人员只取第一个（流水行的关联人是单选）
	if got := personIDOf(json.RawMessage(`[{"id":"ou_1"},{"id":"ou_2"}]`)); got != "ou_1" {
		t.Errorf("多值应取第一个 = %q", got)
	}
}

// TestLedgerRemindText 汇总消息的形态：行数、截断、缺什么。
func TestLedgerRemindText(t *testing.T) {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	cfg.Remind.MaxRowsPerMessage = 2
	rows := []ledgerGapRow{
		{RecordID: "r1", Note: "甲 ｜ 乙 ×1", Amount: "129", Group: "硬件组", Missing: []string{"付款/收款截图"}},
		{RecordID: "r2", Note: "丙", Amount: "60", Group: "宣管组", Missing: []string{"付款/收款截图", "关联人"}},
		{RecordID: "r3", Note: "丁", Amount: "50", Group: "飞镖组", Missing: []string{"付款/收款截图"}},
	}
	text := ledgerRemindText(cfg, rows)
	if !strings.Contains(text, "共 3 行") {
		t.Errorf("应写明总行数: %s", text)
	}
	if strings.Count(text, "付款/收款截图") != 2 {
		t.Errorf("应按 max_rows_per_message 截断到 2 行: %s", text)
	}
	if !strings.Contains(text, "还有 1 行") {
		t.Errorf("应告知还有多少行没列: %s", text)
	}
}

// TestInvoiceRemindText 发票提醒文案：说清缺什么 + 给深链。
func TestInvoiceRemindText(t *testing.T) {
	w := invoiceWaiting{
		Serial:  "202609070001",
		Missing: []string{"发票", "付款记录"},
		Applink: "https://applink.feishu.cn/x",
	}
	text := invoiceRemindText(w)
	for _, want := range []string{"202609070001", "发票", "付款记录", "流动资金", "https://applink.feishu.cn/x"} {
		if !strings.Contains(text, want) {
			t.Errorf("文案缺 %q：%s", want, text)
		}
	}
	// 不缺付款记录时不该出现"流动资金可忽略"那句
	w2 := invoiceWaiting{Serial: "x", Missing: []string{"发票"}}
	if strings.Contains(invoiceRemindText(w2), "流动资金") {
		t.Error("不缺付款记录时不该解释付款记录")
	}
}

// TestRemindRecipient 锁住"测试模式只改收件人、不改别的东西"：
// 不给 -to 时必须发给该单的提交人（该催谁就催谁）；给了 -to 一律改发给那个人。
func TestRemindRecipient(t *testing.T) {
	if got := remindRecipient(RemindOptions{}, "u_submitter"); got != "u_submitter" {
		t.Errorf("默认收件人 = %q，应为该单提交人", got)
	}
	if got := remindRecipient(RemindOptions{ToUserID: "u_me"}, "u_submitter"); got != "u_me" {
		t.Errorf("-to 时收件人 = %q，应为指定的人", got)
	}
}
