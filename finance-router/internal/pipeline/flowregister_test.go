package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
)

func flowCfg() *config.Config {
	cfg := &config.Config{}
	cfg.Dict = config.DefaultDict()
	return cfg
}

// widget 造一个"审批实例里的控件"（值与线上实例同形态）。
func widget(id, name, typ string, value any) feishu.FormWidget {
	raw, _ := json.Marshal(value)
	return feishu.FormWidget{ID: id, Name: name, Type: typ, Value: raw}
}

// TestParseFlowForm 锁住「27-流水登记」的表单解析口径：
// 单选给的是**选项内部 value**（要翻译成文字）、日期是 RFC3339、截图是临时直链数组。
func TestParseFlowForm(t *testing.T) {
	cfg := flowCfg()
	C := func(k string) string { return cfg.Control(config.RoleLedgerRegister, k) }

	// 转入：单选值 = 选项 value；金额在「转账金额」里
	ws := []feishu.FormWidget{
		widget(C("date"), "转账日期", "date", "2026-09-21T15:04:05+08:00"),
		widget(C("kind"), "类型", "radioV2", "m3n27dc0-euksyzgrrz-0"),
		widget(C("transfer_amount"), "转账金额", "amount", 1234.5),
		widget(C("expense_amount"), "支出金额", "amount", nil),
		widget(C("source"), "金额来源", "radioV2", "m2xek5tw-pi5yii5a0s7-1"),
		widget(C("destination"), "金额去向", "radioV2", "m3n294p6-19178gxt9m4-0"),
		widget(C("screenshot"), "转账截图", "attachmentV2", []string{"https://x/authcode/?code=1"}),
		widget(C("note"), "备注", "textarea", "八月的耗材"),
	}
	f := parseFlowForm(cfg, ws)
	if f.Kind != "转入" {
		t.Errorf("类型 = %q，选项 value 应被翻译成「转入」", f.Kind)
	}
	if f.Transfer != 1234.5 || f.Expense != 0 {
		t.Errorf("金额解析错误: 转账=%v 支出=%v", f.Transfer, f.Expense)
	}
	if f.Source != "竞赛经费" {
		t.Errorf("金额来源 = %q，应为竞赛经费", f.Source)
	}
	if f.Destination != "差旅垫付" {
		t.Errorf("金额去向 = %q，应为差旅垫付", f.Destination)
	}
	if len(f.Screenshots) != 1 {
		t.Errorf("转账截图 = %v", f.Screenshots)
	}
	if f.Note != "八月的耗材" {
		t.Errorf("备注 = %q", f.Note)
	}
	wantMS, _ := time.Parse(time.RFC3339, "2026-09-21T15:04:05+08:00")
	if f.DateMS != wantMS.UnixMilli() {
		t.Errorf("转账日期 = %d，应为 %d（RFC3339 → 毫秒）", f.DateMS, wantMS.UnixMilli())
	}
	// 转入 → 金额取转账金额；方向词映射成收支表的「收入」
	if f.Amount() != 1234.5 {
		t.Errorf("Amount() = %v，转入应取转账金额", f.Amount())
	}
	if f.Direction() != "收入" {
		t.Errorf("Direction() = %q，转入应映射成「收入」", f.Direction())
	}

	// 支出：金额取「支出金额」，方向词 = 支出
	f2 := parseFlowForm(cfg, []feishu.FormWidget{
		widget(C("kind"), "类型", "radioV2", "m3n27dc0-gpddu5bqtma-0"),
		widget(C("transfer_amount"), "转账金额", "amount", 999),
		widget(C("expense_amount"), "支出金额", "amount", 48.4),
	})
	if f2.Kind != "支出" || f2.Amount() != 48.4 || f2.Direction() != "支出" {
		t.Errorf("支出解析错误: kind=%q amount=%v dir=%q", f2.Kind, f2.Amount(), f2.Direction())
	}
}

// TestBuildFlowRegisterForm 代建登记单的预填：类型=支出、支出金额=表单金额（总价，2026-10-12 口径）、
// 转账日期=采购完成时间（RFC3339）、备注=项目名+品名规格数量。
func TestBuildFlowRegisterForm(t *testing.T) {
	cfg := flowCfg()
	C := func(k string) string { return cfg.Control(config.RoleLedgerRegister, k) }
	info := &purchaseInfo{ProjectName: "耗材（接口焊锡洗板水）"}
	it := purchaseItem{Name: "焊锡", Qty: 2, Amount: 31.45}

	// 转账日期：只有"当天"才预填（表单对过去的日期报 out of range）——
	// 用 time.Now() 的毫秒值来测"当天"分支。
	form, notes := buildFlowRegisterForm(cfg, info, it, time.Now().UnixMilli())
	if len(form) != 4 || len(notes) != 4 {
		t.Fatalf("应预填 4 项（类型/支出金额/日期/备注），实际 %d: %#v", len(form), form)
	}
	kind := formItem(t, form, C("kind"))
	if kind == nil || kind["type"] != "radioV2" {
		t.Fatalf("类型控件缺失: %#v", kind)
	}
	if kind["value"] != cfg.OptionValue(config.RoleLedgerRegister, "类型", "支出") {
		t.Errorf("类型应预填「支出」的选项 value，实际 %v", kind["value"])
	}
	exp := formItem(t, form, C("expense_amount"))
	if exp == nil || exp["type"] != "amount" || exp["value"] != 31.45 || exp["currency"] != "CNY" {
		t.Errorf("支出金额应预填表单金额（总价）31.45：%#v", exp)
	}
	d := formItem(t, form, C("date"))
	if d == nil || d["type"] != "date" {
		t.Fatalf("转账日期控件缺失: %#v", d)
	}
	ms := dateValueMS(mustJSON(d["value"]))
	if !sameDay(time.UnixMilli(ms), time.Now()) {
		t.Errorf("转账日期 = %d，应为采购完成时间（当天）", ms)
	}
	if n := formItem(t, form, C("note")); n == nil || n["value"] != "耗材（接口焊锡洗板水） ｜ 焊锡 ×2" {
		t.Errorf("备注 = %#v", n)
	}
	// 金额来源/去向/截图是登记人的判断，不预填
	if formItem(t, form, C("source")) != nil || formItem(t, form, C("destination")) != nil ||
		formItem(t, form, C("screenshot")) != nil {
		t.Error("金额来源/金额去向/转账截图不应预填")
	}

	// 不是当天（例如采购是昨天通过的）→ 不预填日期，避免 1390001 out of range
	old, _ := time.Parse(time.RFC3339, "2026-09-21T15:04:05+08:00")
	form2, _ := buildFlowRegisterForm(cfg, info, it, old.UnixMilli())
	if formItem(t, form2, C("date")) != nil {
		t.Error("采购完成时间不是当天时不应预填转账日期（表单会拒）")
	}
	if formItem(t, form2, C("expense_amount")) == nil || formItem(t, form2, C("note")) == nil {
		t.Error("不预填日期时其它项仍要预填")
	}
}

// TestDropFormField / TestIsDateRangeErr 自愈路径：日期被表单拒 → 去掉该项重试。
func TestDropFormField(t *testing.T) {
	form := []map[string]any{{"id": "a"}, {"id": "b"}, {"id": "c"}}
	got := dropFormField(form, "b")
	if len(got) != 2 || got[0]["id"] != "a" || got[1]["id"] != "c" {
		t.Errorf("dropFormField = %#v", got)
	}
	if len(dropFormField(form, "")) != 3 {
		t.Error("空 id 不应改动表单")
	}
	if !isDateRangeErr(fmt.Errorf("HTTP 400 code=1390001 msg=date: 2026-09-21 out of range")) {
		t.Error("应识别出日期超范围错误")
	}
	if isDateRangeErr(fmt.Errorf("HTTP 400 code=1390001 msg=其他错误")) {
		t.Error("不该把其它 1390001 当成日期错误")
	}
}

// TestLedgerOverwriteFields 覆盖写：登记数据优先，但**空值不覆盖**（不抹掉采购写的数据）。
func TestLedgerOverwriteFields(t *testing.T) {
	cfg := flowCfg()
	F := func(k string) string { return cfg.Field("ledger", k) }

	ff := &flowForm{
		Kind: "转入", Transfer: 500, DateMS: 1789800000000,
		Note: "九月的经费", Source: "大创经费", Destination: "物资购买",
		InstanceCode: "REG-1",
	}
	attach := []map[string]string{{"file_token": "tok1"}}
	f := ledgerOverwriteFields(cfg, ff, attach)

	if f[F("direction")] != "收入" {
		t.Errorf("收支方向 = %v，转入应写「收入」", f[F("direction")])
	}
	if f[F("amount")] != 500.0 {
		t.Errorf("金额 = %v", f[F("amount")])
	}
	if f[F("occurred_at")] != int64(1789800000000) {
		t.Errorf("发生日期 = %v", f[F("occurred_at")])
	}
	if f[F("note")] != "九月的经费" || f[F("amount_source")] != "大创经费" {
		t.Errorf("备注/来源 = %v / %v", f[F("note")], f[F("amount_source")])
	}
	// 转入只该有「金额来源」：去向必须被清空（用户 2026-09-30 口径）
	if v, ok := f[F("amount_dest")]; !ok || v != nil {
		t.Errorf("转入时「金额去向」应清空，实际 %#v", f[F("amount_dest")])
	}
	if _, ok := f[F("screenshots")].([]map[string]string); !ok {
		t.Errorf("付款/收款截图应写附件数组，实际 %#v", f[F("screenshots")])
	}
	if link, ok := f[F("flow_id")].(map[string]string); !ok || link["link"] == "" {
		t.Errorf("流水审批ID 应写 {link,text}，实际 %#v", f[F("flow_id")])
	}

	// 登记人没填的项 → 不出现在覆盖字段里
	bare := ledgerOverwriteFields(cfg, &flowForm{Kind: "支出", Expense: 0, InstanceCode: "REG-2"}, nil)
	if _, ok := bare[F("note")]; ok {
		t.Error("备注为空时不应覆盖")
	}
	if _, ok := bare[F("amount")]; ok {
		t.Error("金额为 0 时不应覆盖（别把采购写的金额抹掉）")
	}
	if _, ok := bare[F("occurred_at")]; ok {
		t.Error("日期为空时不应覆盖")
	}
	if bare[F("direction")] != "支出" {
		t.Errorf("类型有值时应写方向，实际 %v", bare[F("direction")])
	}
}

// TestOptionTextFallback 单选值不在字典里时原样返回（有的表单直接给文字，
// 也让"字典没跟上表单改选项"这件事不至于丢值）。
func TestOptionTextFallback(t *testing.T) {
	cfg := flowCfg()
	if got := optionText(cfg, "类型", mustJSON("转入")); got != "转入" {
		t.Errorf("未知选项值应原样返回，实际 %q", got)
	}
	if got := optionText(cfg, "类型", mustJSON(map[string]any{"text": "转入"})); got != "转入" {
		t.Errorf("对象形态应取 text，实际 %q", got)
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// TestPickLedgerRow 认行口径（notify 模式的核心）：备注优先、金额兜底、
// 命中多条**报错而不是随便挑**。
func TestPickLedgerRow(t *testing.T) {
	rows := []ledgerRowView{
		{RecordID: "row1", Note: "耗材 ｜ 焊锡 ×2", Amount: 62.9, Direction: "支出"},
		{RecordID: "row2", Note: "耗材 ｜ 洗板水 ×1", Amount: 27.6, Direction: "支出"},
		{RecordID: "row3", Note: "已登记过的行", Amount: 5, Direction: "支出", FlowID: `[{"link":"x"}]`},
	}
	// ① 备注精确命中
	if id, how, err := pickLedgerRow(rows, &flowForm{Kind: "支出", Expense: 62.9, Note: "耗材 ｜ 焊锡 ×2"}, ""); err != nil || id != "row1" || how != "备注" {
		t.Errorf("备注命中失败: %s %s %v", id, how, err)
	}
	// ② 备注带空白也应命中（登记人手抖多打个空格）
	if id, _, err := pickLedgerRow(rows, &flowForm{Kind: "支出", Expense: 27.6, Note: "  耗材 ｜ 洗板水 ×1  "}, ""); err != nil || id != "row2" {
		t.Errorf("备注去空白后应命中 row2，实际 %s %v", id, err)
	}
	// ③ 备注改了（没命中）→ 用金额兜底
	if id, how, err := pickLedgerRow(rows, &flowForm{Kind: "支出", Expense: 27.6, Note: "我改过备注"}, ""); err != nil || id != "row2" || how != "金额" {
		t.Errorf("金额兜底失败: %s %s %v", id, how, err)
	}
	// ④ 已经登记过的行不能被金额兜底再匹配一次
	if id, _, err := pickLedgerRow(rows, &flowForm{Kind: "支出", Expense: 5, Note: ""}, ""); err != nil || id != "" {
		t.Errorf("已登记的行不该再被匹配: %s %v", id, err)
	}
	// ⑤ 同备注多条 + 金额也分不开 → 报错（宁可不写，也不要把钱记错行）
	dup := []ledgerRowView{
		{RecordID: "a", Note: "同一句备注", Amount: 10, Direction: "支出"},
		{RecordID: "b", Note: "同一句备注", Amount: 10, Direction: "支出"},
	}
	if _, _, err := pickLedgerRow(dup, &flowForm{Kind: "支出", Expense: 10, Note: "同一句备注"}, "REG-1"); err == nil {
		t.Error("同备注同金额多条时应报错而不是猜")
	}
	// ⑥ 同备注多条但金额不同 → 金额能收敛，选那一行
	dup2 := []ledgerRowView{
		{RecordID: "a", Note: "同一句备注", Amount: 10, Direction: "支出"},
		{RecordID: "b", Note: "同一句备注", Amount: 12, Direction: "支出"},
	}
	if id, how, err := pickLedgerRow(dup2, &flowForm{Kind: "支出", Expense: 12, Note: "同一句备注"}, ""); err != nil || id != "b" || how != "备注+金额" {
		t.Errorf("备注+金额收敛失败: %s %s %v", id, how, err)
	}
	// ⑦ 流水审批ID 里已经有这张登记单 → 直接命中（事件重放）
	rows2 := []ledgerRowView{{RecordID: "r", FlowID: `[{"link":"...instanceId%3DABC-123"}]`}}
	if id, how, _ := pickLedgerRow(rows2, &flowForm{}, "ABC-123"); id != "r" || how != "流水审批ID" {
		t.Errorf("按流水审批ID命中失败: %s %s", id, how)
	}
}

// TestRegisterCodeFromFlowID 从「流水审批ID」的值里取回登记单 code。
func TestRegisterCodeFromFlowID(t *testing.T) {
	link := `[{"link":"https://applink.feishu.cn/client/mini_program/open?mode=appCenter&path=pc%2Fpages%2Fin-process%2Findex%3FinstanceId%3D4A4EDC04-F04B-4056-8A2A-95C0D007BE50","text":"查看流水登记"}]`
	if got := registerCodeFromFlowID(link); got != "4A4EDC04-F04B-4056-8A2A-95C0D007BE50" {
		t.Errorf("registerCodeFromFlowID = %q", got)
	}
	if got := registerCodeFromFlowID(""); got != "" {
		t.Errorf("空值应为空串，实际 %q", got)
	}
}

// TestBuildRegisterNotice 私信正文必须带上"要照抄的备注"（那是后面认行的键）。
func TestBuildRegisterNotice(t *testing.T) {
	cfg := flowCfg()
	info := &purchaseInfo{
		InstanceCode: "P-1", ProjectName: "耗材（接口焊锡洗板水）",
		Items: []purchaseItem{{Name: "焊锡", Qty: 2, Amount: 31.45}, {Name: "洗板水", Qty: 1, Amount: 27.6}},
	}
	text := buildRegisterNotice(cfg, info)
	for _, want := range []string{
		"采购审批「耗材（接口焊锡洗板水）」已通过，请为下面 2 笔流水各发一张「27-流水登记」",
		"1. 焊锡　金额 31.45（数量 2）",
		"备注请照抄：耗材（接口焊锡洗板水） ｜ 焊锡 ×2",
		"2. 洗板水　金额 27.60（数量 1）",
		"备注请照抄：耗材（接口焊锡洗板水） ｜ 洗板水 ×1",
		"类型选「支出」",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("私信正文缺少 %q：\n%s", want, text)
		}
	}
}

// TestBuildRegisterDraftNotice draft 模式私信：一句结论 + 每张单一行 + 一行"补什么"。
func TestBuildRegisterDraftNotice(t *testing.T) {
	cfg := flowCfg()
	info := &purchaseInfo{
		InstanceCode: "P-1", ProjectName: "耗材",
		Items: []purchaseItem{{Name: "焊锡", Qty: 2, Amount: 31.45}, {Name: "洗板水", Qty: 1, Amount: 27.6}},
	}
	text := buildRegisterDraftNotice(cfg, info, []string{"REG-1", "REG-2"})
	for _, want := range []string{
		"已通过，代建了 2 张「27-流水登记」待你补齐",
		"1. 焊锡（31.45）",
		"2. 洗板水（27.60）",
		"补：转账日期 / 转账截图 / 金额来源 / 金额去向",
		"全部明细登记完后自动开「27发票收集」",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("draft 私信缺少 %q：\n%s", want, text)
		}
	}
	if strings.Contains(text, "提交即通过") {
		t.Error("draft 模式有审批人，不该再说「提交即通过」")
	}
	// 预览（还没有登记单 code）时不 panic，用占位说明
	if got := buildRegisterDraftNotice(cfg, info, make([]string, 2)); !strings.Contains(got, "代建后这里是登记单链接") {
		t.Errorf("无 code 时应有占位说明：\n%s", got)
	}
}

// TestDraftStateFor draft_state 是补漏扫描的幂等锚点，口径不能含糊。
func TestDraftStateFor(t *testing.T) {
	if got := draftStateFor("notify", "", ""); got != "awaiting_register" {
		t.Errorf("notify 成功应为 awaiting_register，实际 %q", got)
	}
	if got := draftStateFor("notify", "", "230013"); got != "failed" {
		t.Errorf("私信失败应记 failed（好让补漏重试），实际 %q", got)
	}
	if got := draftStateFor("draft", "", ""); got != "awaiting_applicant" {
		t.Errorf("draft 模式应为 awaiting_applicant，实际 %q", got)
	}
	if got := draftStateFor("", "INV-1", ""); got != "awaiting_applicant" {
		t.Errorf("旧流程（直接开票）应为 awaiting_applicant，实际 %q", got)
	}
}

// TestDefinitionNeedsApprover 「能不能代建后撤回」的判据：定义里有没有真实审批人节点。
func TestDefinitionNeedsApprover(t *testing.T) {
	if definitionNeedsApprover(nil) {
		t.Error("nil 定义应视为没有审批人")
	}
	// 实测「27-流水登记」：只有 发起/结束（都不需要审批人）→ 建单即自动通过、撤回报 10112
	// 改定义**之前**的实测结构：只有 发起/结束 → 建单即 APPROVED、撤回报 10112
	autoPass := &feishu.ApprovalDefinition{NodeList: []feishu.Node{
		{Name: "发起", NodeType: "AND"},
		{Name: "结束", NodeType: "AND"},
	}}
	if definitionNeedsApprover(autoPass) {
		t.Error("只有发起/结束的定义应判定为没有审批人")
	}
	// 改定义**之后**的实测结构：[审批, 结束, 发起] → 建单后 PENDING，任务在审批人手上。
	// ★ 注意 need_approver 在本租户恒为 false（连有真实审批人的 27发票收集 也是 false），
	//   所以判据只能是"节点名"，这里刻意把 NeedApprover 写成 false 来锁住这一点。
	withApprover := &feishu.ApprovalDefinition{NodeList: []feishu.Node{
		{Name: "审批", NodeType: "AND", NeedApprover: false},
		{Name: "结束", NodeType: "AND", NeedApprover: false},
		{Name: "发起", NodeType: "AND", NeedApprover: false},
	}}
	if !definitionNeedsApprover(withApprover) {
		t.Error("有「审批」节点时应判定为可以代建后撤回（不能依赖 need_approver）")
	}
}

// 「被拒绝」只认 REJECTED / 已拒绝 —— 撤回/取消一律不算
// （用户 2026-09-29 口径：登记人自己撤回多半是想改了重交，
//
//	当成"个人垫付"是误伤）。
func TestIsRegisterRejected(t *testing.T) {
	yes := []string{"REJECTED", "rejected", "已拒绝"}
	for _, s := range yes {
		if !IsRegisterRejected(s) {
			t.Errorf("%q 应判为「被拒绝」", s)
		}
	}
	no := []string{"PENDING", "APPROVED", "CANCELED", "REVERTED", "TERMINATED",
		"DELETED", "审批中", "已通过", "已撤回", "已撤销", "已终止", "已删除", ""}
	for _, s := range no {
		if IsRegisterRejected(s) {
			t.Errorf("%q 不该判为「被拒绝」（撤回/取消不算）", s)
		}
	}
}

// 采购申请表的 SourceID 有两种形态：服务写的裸实例 code、历史导入的 base64 复合串。
// 标「个人垫付」时必须两种都认得出，否则会漏标。
func TestSourceMatchesPurchase(t *testing.T) {
	code := "AAAAAAAA-1111-2222-3333-444444444444"
	cases := []struct {
		sid  string
		want bool
	}{
		{code, true},        // 服务写：裸 code
		{code + "-1", true}, // 带序号后缀
		{"BBBBBBBB-1111-2222-3333-444444444444", false},
		{"", false},
		{"NzY1NzQ3ODAxMzQxOTgzNDU1MzowMTRDNjgxMS04NTIyLTQxODEtQTIyOS01MzNGOTY1M0U3NDktMTplZTNhNzliYzVkMTI0YTM2NDk5ZDI0YzRlNjkzZmNhOTox", false},
	}
	for _, c := range cases {
		if got := sourceMatchesPurchase(c.sid, code); got != c.want {
			t.Errorf("sourceMatchesPurchase(%.20q…) = %v, want %v", c.sid, got, c.want)
		}
	}
	// base64 形态：解出来的实例 code 必须能匹配
	b64 := "NzY1NzQ3ODAxMzQxOTgzNDU1MzowMTRDNjgxMS04NTIyLTQxODEtQTIyOS01MzNGOTY1M0U3NDktMTplZTNhNzliYzVkMTI0YTM2NDk5ZDI0YzRlNjkzZmNhOTox"
	if !sourceMatchesPurchase(b64, "014C6811-8522-4181-A229-533F9653E749") {
		t.Error("base64 复合 SourceID 应能解出实例 code 并匹配")
	}
}

// 「按类型二选一」（用户 2026-09-30）：
//
//	转入(收入) → 只填金额来源；科目 / 项目组 / 金额去向 一律清空
//	支出       → 只填金额去向；金额来源 清空（科目/项目组由采购落行时写，不动）
//	类型缺失   → 什么都不清（避免误抹）
func TestLedgerOverwriteFieldsByKind(t *testing.T) {
	cfg := flowCfg()
	F := func(k string) string { return cfg.Field("ledger", k) }
	cleared := func(f map[string]any, key string) bool {
		v, ok := f[F(key)]
		return ok && v == nil
	}

	// ① 转入：清科目/项目组/去向，写来源
	income := &flowForm{Kind: "转入", Source: "学校报销", Destination: "物资购买", InstanceCode: "X"}
	f := ledgerOverwriteFields(cfg, income, nil)
	if f[F("direction")] != "收入" {
		t.Errorf("转入的方向应为收入，得到 %v", f[F("direction")])
	}
	for _, k := range []string{"subject", "group", "amount_dest"} {
		if !cleared(f, k) {
			t.Errorf("收入行应清空 %s，得到 %#v", F(k), f[F(k)])
		}
	}
	if f[F("amount_source")] != "学校报销" {
		t.Errorf("收入行应写金额来源，得到 %#v", f[F("amount_source")])
	}

	// ② 支出：清来源，写去向；**不动**科目/项目组
	expense := &flowForm{Kind: "支出", Source: "学校报销", Destination: "物资购买", InstanceCode: "Y"}
	f2 := ledgerOverwriteFields(cfg, expense, nil)
	if f2[F("direction")] != "支出" {
		t.Errorf("支出的方向应为支出，得到 %v", f2[F("direction")])
	}
	if !cleared(f2, "amount_source") {
		t.Errorf("支出行应清空金额来源，得到 %#v", f2[F("amount_source")])
	}
	if f2[F("amount_dest")] != "物资购买" {
		t.Errorf("支出行应写金额去向，得到 %#v", f2[F("amount_dest")])
	}
	for _, k := range []string{"subject", "group"} {
		if _, ok := f2[F(k)]; ok {
			t.Errorf("支出时不该动 %s（采购已写好）", F(k))
		}
	}

	// ③ 类型缺失：四个列都不碰
	f3 := ledgerOverwriteFields(cfg, &flowForm{InstanceCode: "Z"}, nil)
	for _, k := range []string{"subject", "group", "amount_source", "amount_dest"} {
		if _, ok := f3[F(k)]; ok {
			t.Errorf("类型未填时不该动 %s", F(k))
		}
	}

	// ④ 2026-10-12 用户口径：**非流动资金**的支出要保留「金额来源」。
	//    个人先垫 / 老师先垫的钱，来源正是要记的东西，不能被"支出就清"抹掉。
	for _, src := range []string{"指导老师垫付", "众筹资金（个人补贴）"} {
		ff := &flowForm{Kind: "支出", Source: src, Destination: "物资购买", InstanceCode: "P"}
		got := ledgerOverwriteFields(cfg, ff, nil)
		if v, ok := got[F("amount_source")]; !ok || v == nil || v != src {
			t.Errorf("支出 + 来源=%s 应保留金额来源，得到 %#v", src, got[F("amount_source")])
		}
		if got[F("amount_dest")] != "物资购买" {
			t.Errorf("支出 + 来源=%s 仍应写金额去向", src)
		}
	}
	// 来源为空（登记人没填）→ 不猜、不清
	f5 := ledgerOverwriteFields(cfg, &flowForm{Kind: "支出", Destination: "物资购买", InstanceCode: "Q"}, nil)
	if v, ok := f5[F("amount_source")]; ok {
		t.Errorf("支出但来源为空时不该动金额来源，得到 %#v", v)
	}
}
