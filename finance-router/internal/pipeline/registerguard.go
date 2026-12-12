package pipeline

// 流水登记单的"提交后守卫"（2026-12-06 用户口径）。
//
// 背景：采购审批通过后，服务会**以采购提交人的名义**代建 1 张「27-流水登记」并预填
// （类型=支出 / 是否走流动资金=是 / 金额去向=物资购买 / 支出金额=明细合计 /
// 转账日期=建单当天），然后退回到发起人，让他补转账截图后提交。
//
// 提交之后、审批人处理之前，这个守卫做三件事：
//
//	① 金额 = 采购明细合计（按分比）且 4 个预填项都没被改 → 扮演登记人（肖瑞帆）自动同意；
//	② 任何一项不符 → 退回到发起人（同一张单改完重提），并私信原因；
//	③ 不是肖瑞帆手动提交、又查不到采购来源的单 → 一律退回（用户 2026-12-06 口径）。
//
// 为什么用"退回"而不是"拒绝"：拒绝会结束整个审批流程，流水行就没法再回写；
// 退回是同一张单原地改完重提（与发票单的自动退回同一套，见 reviewflow.go）。
//
// 生效范围：只处理**建单时间 ≥ flow_register.auto_guard_since** 的登记单 ——
// 上线前已经积压的在途单（发起人还是肖瑞帆）仍由人工收尾，不参与自动判定。

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// RegisterGuardOptions 是守卫的入参。
type RegisterGuardOptions struct {
	CfgPath  string
	Instance string
	DryRun   bool
}

// 守卫校验通过的"期望值"（与 buildPurchaseRegisterForm 的预填一致）。
const (
	registerGuardKind           = "支出"
	registerGuardWorkingCapital = "是"
	registerGuardDestination    = "物资购买"
)

// guardCST 是业务时区（+08:00）。用固定时区而不是 time.Local：
// 机器人/本地开发机的 TZ 不一定一致，而"建单当天"必须按团队所在时区判。
var guardCST = time.FixedZone("UTC+8", 8*3600)

// GuardPurchaseRegister 是「27-流水登记」提交后的自动校验入口（幂等，可反复跑）。
//
// 调用点：
//   - 常驻服务收到登记单的审批任务/实例事件时；
//   - 补漏扫描（默认每 2 天一次，兜住事件丢失）；
//   - 手动排错：cmd/flowregister -guard <实例code> [-dry-run]。
func GuardPurchaseRegister(ctx context.Context, opts RegisterGuardOptions) error {
	cfgPath := opts.CfgPath
	if cfgPath == "" {
		p, err := config.FindConfigFile()
		if err != nil {
			return err
		}
		cfgPath = p
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if opts.Instance == "" {
		return fmt.Errorf("必须指定流水登记实例 code")
	}
	appr, ok := cfg.ApprovalByRole(config.RoleLedgerRegister)
	if !ok || appr.Code == "" {
		return fmt.Errorf("配置缺少 role=ledger_register 的审批")
	}
	registerUser := strings.TrimSpace(cfg.RegisterUserID())
	if registerUser == "" {
		return fmt.Errorf("config 缺 flow_register.user_id（登记人/自动通过身份）")
	}
	since, hasSince := cfg.AutoGuardSince()
	if !hasSince {
		fmt.Println("  · 未配置 flow_register.auto_guard_since → 不参与自动校验")
		return nil
	}

	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	det, _, err := client.GetInstanceDetail(ctx, opts.Instance)
	if err != nil {
		return fmt.Errorf("读登记实例 %s: %w", short(opts.Instance), err)
	}
	if !strings.EqualFold(det.Status, "PENDING") {
		guardQuiet(opts.DryRun, "  · 登记单 %s 状态 %s，无需自动校验\n", short(det.InstanceCode), det.Status)
		return nil
	}
	// 建单时间早于生效点（上线前积压的在途单）→ 仍走人工。
	if startMS, perr := strconv.ParseInt(strings.TrimSpace(det.StartTime), 10, 64); perr == nil {
		if time.UnixMilli(startMS).Before(since) {
			guardQuiet(opts.DryRun, "  · 登记单 %s 建单于 %s（早于 auto_guard_since）→ 人工收尾，不自动校验\n",
				short(det.InstanceCode), time.UnixMilli(startMS).In(guardCST).Format("2006-01-02 15:04"))
			return nil
		}
	}

	// 还在"退回发起人待提交"状态（timeline 最后一次退回之后没有重新提交）→ 什么都不做。
	if registerWaitingForApplicant(det) {
		guardQuiet(opts.DryRun, "  · 登记单 %s 仍在发起人待提交状态，跳过\n", short(det.InstanceCode))
		return nil
	}

	pending := pendingTasks(det)
	if len(pending) == 0 {
		guardQuiet(opts.DryRun, "  · 登记单 %s 没有待办任务（可能在自动通过节点），跳过\n", short(det.InstanceCode))
		return nil
	}

	// 本地留痕决定这是不是"采购审批自动创建"的单。
	reg, hasReg, err := db.GetFlowRegister(ctx, opts.Instance)
	if err != nil {
		return fmt.Errorf("读本地登记单留痕失败: %w", err)
	}

	// ① 手动提交的单（本地没有我们的留痕）：非肖瑞帆 → 退回。
	if !hasReg || reg.PurchaseInstanceCode == "" {
		if det.UserID == registerUser {
			guardQuiet(opts.DryRun, "  · 登记单 %s 是肖瑞帆手动提交（无采购来源），允许\n", short(det.InstanceCode))
			return nil
		}
		reason := "这张「27-流水登记」不是采购审批通过后自动创建的（查不到采购来源），系统已退回。" +
			"流水登记须由财务发起；如确需手工登记，请联系财务。"
		return guardRollback(ctx, cfg, client, db, det, pending[0], reason, opts.DryRun)
	}
	// ② 老口径（一条明细一张登记单）不参与自动判定：仍由人工审批。
	if reg.ItemIndex > 0 {
		guardQuiet(opts.DryRun, "  · 登记单 %s 是旧口径（明细单 #%d），保持人工审批\n",
			short(det.InstanceCode), reg.ItemIndex)
		return nil
	}

	// ★ 新口径必须等"退回发起人 → 发起人重新提交"走完才判定。
	//   刚代建出来（还没退回）的单如果直接判，会在申请人补转账截图之前就自动通过；
	//   退回失败（blocked）的单同理，留给人工/采购重跑处理。
	if !registerApplicantResubmitted(det) {
		guardQuiet(opts.DryRun, "  · 登记单 %s 还没走完「退回发起人 → 重新提交」，跳过\n",
			short(det.InstanceCode))
		return nil
	}

	// ③ 新口径整采购一张：校验金额 + 4 个预填项。
	purchaseDet, _, err := client.GetInstanceDetail(ctx, reg.PurchaseInstanceCode)
	if err != nil {
		return fmt.Errorf("读采购实例 %s: %w", short(reg.PurchaseInstanceCode), err)
	}
	if !strings.EqualFold(purchaseDet.Status, "APPROVED") {
		guardQuiet(opts.DryRun, "  · 采购 %s 状态 %s（非已通过）→ 不自动通过，留人工\n",
			short(purchaseDet.InstanceCode), purchaseDet.Status)
		return nil
	}
	info, err := parsePurchase(purchaseDet)
	if err != nil {
		return fmt.Errorf("解析采购实例 %s: %w", short(purchaseDet.InstanceCode), err)
	}
	total := purchaseRegisterTotal(info)
	if total <= 0 {
		// 金额 ≤0（或解析异常）不自动通过：这种单子需要人看一眼。
		alert := fmt.Sprintf("⚠ 流水登记单 %s 对应的采购「%s」明细合计为 %.2f（≤0），未自动通过，请人工处理。",
			short(det.InstanceCode), info.ProjectName, total)
		guardNotify(ctx, cfg, client, registerUser, alert, "流水登记自动通过需要人工处理")
		return nil
	}

	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return fmt.Errorf("解析登记表单: %w", err)
	}
	ff := parseFlowForm(cfg, ws)
	reasons := registerGuardMismatches(ff, total, det.StartTime)
	if len(reasons) == 0 {
		return guardApprove(ctx, cfg, client, db, det, pending, registerUser, info, total, opts.DryRun)
	}
	reason := "系统自动校验未通过：" + strings.Join(reasons, "；") +
		"。请按采购审批的预填值改回后重新提交（不要撤回）。"
	return guardRollback(ctx, cfg, client, db, det, pending[0], reason, opts.DryRun)
}

// registerGuardMismatches 返回所有"与预填值不一致"的原因（空 = 全部一致）。
//
// 校验的 4 个预填项：类型 / 是否走流动资金 / 金额去向 / 转账日期，
// 外加单独比对的「支出金额 = 采购明细合计」（按分）。
func registerGuardMismatches(f *flowForm, total float64, startMS string) []string {
	var reasons []string

	if f.Kind != registerGuardKind {
		reasons = append(reasons, fmt.Sprintf("类型被改为「%s」（应为「%s」）", emptyWord(f.Kind), registerGuardKind))
	}
	if f.WorkingCapital != registerGuardWorkingCapital {
		reasons = append(reasons, fmt.Sprintf("是否走流动资金被改为「%s」（应为「%s」）",
			emptyWord(f.WorkingCapital), registerGuardWorkingCapital))
	}
	if f.Destination != registerGuardDestination {
		reasons = append(reasons, fmt.Sprintf("金额去向被改为「%s」（应为「%s」）",
			emptyWord(f.Destination), registerGuardDestination))
	}
	if want, got := guardCents(total), guardCents(f.Expense); got != want {
		reasons = append(reasons, fmt.Sprintf("支出金额被改为 %.2f（应为 %.2f，即采购明细合计）",
			float64(got)/100, float64(want)/100))
	}
	// 转账日期：必须是建单时程序选的那一天（跨天提交但没改日期 → 仍算一致）。
	if startMS != "" {
		if start, err := strconv.ParseInt(strings.TrimSpace(startMS), 10, 64); err == nil {
			wantDay := time.UnixMilli(start).In(guardCST).Format("2006-01-02")
			if f.DateMS <= 0 {
				reasons = append(reasons, fmt.Sprintf("转账日期被清空（应为 %s）", wantDay))
			} else if gotDay := time.UnixMilli(f.DateMS).In(guardCST).Format("2006-01-02"); gotDay != wantDay {
				reasons = append(reasons, fmt.Sprintf("转账日期被改为 %s（建单时程序选的是 %s）",
					gotDay, wantDay))
			}
		}
	}
	return reasons
}

// registerWaitingForApplicant 判断实例是不是"已退回发起人、还没重新提交"。
//
// 依据 timeline：最后一次 ROLLBACK_SELECTED 之后如果没有 PASS(START)（重新提交），
// 就还在等待发起人。新建但退回失败的单没有 ROLLBACK_SELECTED → 视为已提交（交给审批人）。
func registerWaitingForApplicant(det *feishu.InstanceDetail) bool {
	lastRollback := -1
	for i, t := range det.Timeline {
		if strings.EqualFold(t.Type, "ROLLBACK_SELECTED") {
			lastRollback = i
		}
	}
	if lastRollback < 0 {
		return false
	}
	for _, t := range det.Timeline[lastRollback+1:] {
		if strings.EqualFold(t.Type, "PASS") && strings.EqualFold(t.NodeKey, "START") {
			return false
		}
	}
	return true
}

// registerApplicantResubmitted 判断"服务代建的单已经退回给发起人、且发起人确实重新提交过"。
//
// 只用于整采购（新口径）的自动判定：刚建出来（timeline 里还没有 ROLLBACK_SELECTED）
// 或退回失败的单不算 —— 否则会在申请人补转账截图之前就自动通过。
func registerApplicantResubmitted(det *feishu.InstanceDetail) bool {
	lastRollback := -1
	for i, t := range det.Timeline {
		if strings.EqualFold(t.Type, "ROLLBACK_SELECTED") {
			lastRollback = i
		}
	}
	if lastRollback < 0 {
		return false
	}
	for _, t := range det.Timeline[lastRollback+1:] {
		if strings.EqualFold(t.Type, "PASS") && strings.EqualFold(t.NodeKey, "START") {
			return true
		}
	}
	return false
}

// pendingTasks 取当前所有待办任务（保序）。
func pendingTasks(det *feishu.InstanceDetail) []feishu.TaskItem {
	var out []feishu.TaskItem
	for _, t := range det.TaskList {
		if strings.EqualFold(t.Status, "PENDING") {
			out = append(out, t)
		}
	}
	return out
}

// guardApprove 扮演登记人（肖瑞帆）同意全部待办任务。
//
// 只认"待办当前就在肖瑞帆名下"：审批定义若被改成"发起人本人"或换了审批人，
// 绝不代同意（那等于绕过审批），改为告警留人工。
func guardApprove(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, det *feishu.InstanceDetail, pending []feishu.TaskItem,
	registerUser string, info *purchaseInfo, total float64, dryRun bool) error {

	for _, t := range pending {
		if strings.TrimSpace(t.UserID) != registerUser {
			alert := fmt.Sprintf("⚠ 流水登记单 %s 的待办在「%s」名下，不是肖瑞帆（%s），"+
				"为避免绕过审批，系统没有自动通过，请人工处理。",
				short(det.InstanceCode), emptyWord(t.UserID), registerUser)
			guardNotify(ctx, cfg, client, registerUser, alert, "流水登记自动通过需要人工处理")
			return nil
		}
	}
	comment := fmt.Sprintf("系统自动通过：支出金额与预填项与采购审批「%s」一致（%d 项明细，合计 %.2f 元）",
		info.ProjectName, len(info.Items), total)
	if dryRun {
		fmt.Printf("  [dry-run] 登记单 %s → 会扮演 %s 自动同意（%s）\n",
			short(det.InstanceCode), registerUser, comment)
		return nil
	}
	for _, t := range pending {
		if err := client.ApproveTask(ctx, det.ApprovalCode, det.InstanceCode, t.UserID, t.ID, comment); err != nil {
			// OR/或签节点：前一个同意后流程已结束，后面的任务报 has ended 属正常。
			if strings.Contains(err.Error(), "has ended") {
				break
			}
			return fmt.Errorf("自动同意任务 %s 失败: %w", short(t.ID), err)
		}
	}
	guardLog("  ✓ 登记单 %s 自动通过（与采购审批一致，合计 %.2f，%d 项明细）\n",
		short(det.InstanceCode), total, len(info.Items))
	if _, err := db.AppendAuditNote(ctx, "system", fmt.Sprintf(
		"流水登记自动通过：实例 %s（采购 %s，%d 项明细，合计 %.2f）",
		det.InstanceCode, info.InstanceCode, len(info.Items), total)); err != nil {
		fmt.Printf("    ⚠ 写链说明失败（不影响通过）: %v\n", err)
	}
	return nil
}

// guardRollback 把登记单退回到发起人（同一张单改完重提），并私信发起人原因。
func guardRollback(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, det *feishu.InstanceDetail, task feishu.TaskItem,
	reason string, dryRun bool) error {

	if dryRun {
		fmt.Printf("  [dry-run] 登记单 %s → 会退回到发起人 %s，原因：%s\n",
			short(det.InstanceCode), emptyWord(det.UserID), reason)
		return nil
	}
	if err := client.SpecifiedRollback(ctx, task.UserID, task.ID, []string{"START"}, reason); err != nil {
		return fmt.Errorf("退回到发起人失败: %w", err)
	}
	guardLog("  ↩ 登记单 %s 已退回发起人（%s）\n", short(det.InstanceCode), reason)
	if _, err := db.AppendAuditNote(ctx, "system", fmt.Sprintf(
		"流水登记自动退回：实例 %s（%s）", det.InstanceCode, reason)); err != nil {
		fmt.Printf("    ⚠ 写链说明失败（不影响退回）: %v\n", err)
	}
	// 私信发起人（退回原因也写在审批时间线里，消息只是让他尽快看到）。
	if strings.TrimSpace(det.UserID) != "" {
		_ = sendWithAdminFallback(ctx, cfg, client, det.UserID,
			"【流水登记】系统退回了你的流水登记单，原因：\n"+reason+
				"\n请在同一张单里按原预填值改回后重新提交；不要点「撤回」（会作废整笔采购）。",
			"流水登记单被系统退回")
	}
	return nil
}

// guardNotify 把守卫的告警私信给登记人（失败时兜底给管理员）。
func guardNotify(ctx context.Context, cfg *config.Config, client *feishu.Client,
	userID, text, hint string) {

	if err := sendWithAdminFallback(ctx, cfg, client, userID, text, hint); err != nil {
		fmt.Printf("  ⚠ 守卫告警私信失败: %v\n", err)
	}
}

// guardLog 打印"有动作"的日志（自动通过 / 退回），常驻服务里必须看得见。
func guardLog(format string, args ...any) { fmt.Printf(format, args...) }

// guardQuiet 打印"跳过"类信息：只有 dry-run（人工排错）时才输出 ——
// 常驻服务每次补漏（默认每 2 天）都会扫一遍，全部打印会把日志刷满。
func guardQuiet(dryRun bool, format string, args ...any) {
	if dryRun {
		fmt.Printf(format, args...)
	}
}

// guardCents 把金额换算成"分"（四舍五入到分），金额比较一律按分比。
func guardCents(v float64) int64 { return int64(math.Round(v * 100)) }

// emptyWord 把空串换成「（空）」，让退回原因可读。
func emptyWord(s string) string {
	if strings.TrimSpace(s) == "" {
		return "（空）"
	}
	return s
}
