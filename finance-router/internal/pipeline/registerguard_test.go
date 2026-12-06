package pipeline

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coffee/finance-router/internal/feishu"
)

// TestRegisterGuardMismatches 锁住 2026-12-06 的自动校验口径：
//   - 金额按"分"比（差 0.01 也算不一致）；
//   - 4 个预填项：类型 / 是否走流动资金 / 金额去向 / 转账日期；
//   - 转账日期只比"天"：跨天提交但没改日期不算改（程序预填的是建单当天）；
//   - 备注 / 金额来源 / 转账截图不参与校验（由申请人自己填）。
func TestRegisterGuardMismatches(t *testing.T) {
	start := time.Date(2026, 12, 6, 18, 30, 0, 0, guardCST)
	ms := func(t time.Time) int64 { return t.UnixMilli() }
	startStr := strconv.FormatInt(start.UnixMilli(), 10)

	good := func() *flowForm {
		return &flowForm{
			Kind:           "支出",
			WorkingCapital: "是",
			Destination:    "物资购买",
			Expense:        30.50,
			DateMS:         ms(start),
			Note:           "随便改的备注（不参与校验）",
			Source:         "",
		}
	}
	// 预填项都对 → 没有原因。
	if reasons := registerGuardMismatches(good(), 30.50, startStr); len(reasons) != 0 {
		t.Fatalf("全部一致时不应有原因，实际 %v", reasons)
	}

	// 同日不同时刻（申请人只改了时间、日期没变）→ 不算改日期。
	f := good()
	f.DateMS = ms(start.Add(-3 * time.Hour))
	if reasons := registerGuardMismatches(f, 30.50, startStr); len(reasons) != 0 {
		t.Errorf("同一天内改时刻不应算改日期，实际 %v", reasons)
	}

	// 逐项改坏 → 每项都要报出来（一次说清）。
	f = good()
	f.Kind = "转入"
	f.WorkingCapital = "否"
	f.Destination = "差旅垫付"
	f.Expense = 30.49
	f.DateMS = ms(start.AddDate(0, 0, -1))
	reasons := registerGuardMismatches(f, 30.50, startStr)
	joined := strings.Join(reasons, "；")
	for _, want := range []string{"类型", "是否走流动资金", "金额去向", "支出金额", "转账日期"} {
		if !strings.Contains(joined, want) {
			t.Errorf("原因里缺少「%s」：%v", want, reasons)
		}
	}

	// 日期被清空也要报（表单控件值缺失）。
	f = good()
	f.DateMS = 0
	if reasons := registerGuardMismatches(f, 30.50, startStr); len(reasons) == 0 ||
		!strings.Contains(strings.Join(reasons, "；"), "转账日期") {
		t.Errorf("日期被清空应报原因，实际 %v", reasons)
	}
}

// TestParseFlowFormWorkingCapital 锁住新控件「是否走流动资金」的解析：
// 实例里单选给的是选项 value（mv50y1b6-…），要翻译成「是/否」再参与校验。
func TestParseFlowFormWorkingCapital(t *testing.T) {
	cfg := flowCfg()
	id := cfg.Control("ledger_register", "working_capital")
	if id == "" {
		t.Fatal("config 字典缺 ledger_register 的 working_capital 控件 id")
	}
	if got := cfg.OptionValue("ledger_register", "是否走流动资金", "是"); got == "" {
		t.Fatal("config 字典缺「是否走流动资金=是」的选项 value")
	}
	f := parseFlowForm(cfg, []feishu.FormWidget{
		widget(id, "是否走流动资金", "radioV2", cfg.OptionValue("ledger_register", "是否走流动资金", "是")),
	})
	if f.WorkingCapital != "是" {
		t.Errorf("是否走流动资金 = %q，应为「是」", f.WorkingCapital)
	}
}

// TestRegisterApplicantResubmitted 锁住新口径的一个保命判据：
// 代建刚建出来（还没退回）的单**不能**自动判定，否则会在申请人补转账截图前就自动通过。
func TestRegisterApplicantResubmitted(t *testing.T) {
	mk := func(items ...feishu.TimelineItem) *feishu.InstanceDetail {
		return &feishu.InstanceDetail{Timeline: items}
	}
	if registerApplicantResubmitted(mk(feishu.TimelineItem{Type: "START"})) {
		t.Error("刚建单（没有退回记录）→ 不能判定为已重新提交")
	}
	if registerApplicantResubmitted(mk(
		feishu.TimelineItem{Type: "START"},
		feishu.TimelineItem{Type: "ROLLBACK_SELECTED"},
	)) {
		t.Error("退回后还没提交 → 不能判定为已重新提交")
	}
	if !registerApplicantResubmitted(mk(
		feishu.TimelineItem{Type: "START"},
		feishu.TimelineItem{Type: "ROLLBACK_SELECTED"},
		feishu.TimelineItem{Type: "PASS", NodeKey: "START"},
	)) {
		t.Error("退回后发起人重新提交 → 应判定为已重新提交")
	}
}

// TestRegisterWaitingForApplicant 锁住"待提交 vs 已提交"的判据：
// timeline 最后一次 ROLLBACK_SELECTED 之后没有 PASS(START) = 还在等发起人提交。
func TestRegisterWaitingForApplicant(t *testing.T) {
	base := func(types ...string) *feishu.InstanceDetail {
		d := &feishu.InstanceDetail{}
		for _, typ := range types {
			nodeKey := ""
			if typ == "PASS" {
				nodeKey = "START"
			}
			d.Timeline = append(d.Timeline, feishu.TimelineItem{Type: typ, NodeKey: nodeKey})
		}
		return d
	}
	if !registerWaitingForApplicant(base("START", "ROLLBACK_SELECTED")) {
		t.Error("退回后没有重新提交 → 应判定为待提交")
	}
	if registerWaitingForApplicant(base("START", "ROLLBACK_SELECTED", "PASS")) {
		t.Error("退回后已重新提交 → 不应判定为待提交")
	}
	if registerWaitingForApplicant(base("START")) {
		t.Error("从没退回过的实例（建单即已提交）→ 不应判定为待提交")
	}
	// 两次退回：最后一次之后没有 PASS → 仍是待提交。
	if !registerWaitingForApplicant(base("START", "ROLLBACK_SELECTED", "PASS",
		"ROLLBACK_SELECTED")) {
		t.Error("第二次退回后没有重新提交 → 应判定为待提交")
	}
}
