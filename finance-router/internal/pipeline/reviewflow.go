// reviewflow 是「27发票收集」审批的新状态机（docs/archive/30-review/33 §4）：
//
//	校验没问题 → 服务自动同意该审批（全部行都干净才自动同意）
//	校验有问题 → 该行人工审核=驳回，等人在飞书里处理
//	审批一旦 已通过（机器或人）→ 该实例所有行 人工审核=通过 → 归档到「报销整合」
//
// 触发源是**审批状态事件**（approval_instance），不是多维表格单元格变更，
// 所以既不需要 bitable_record_changed 订阅，也不需要定时轮询。
package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// AutoApproveIfClean 在同步完成后调用：若该实例**全部行**核对一致（无 problem），
// 就扮演当前节点审批人自动同意该审批。任一行有问题则什么都不做。
//
// ★ 2026-10-16 用户拍板（现行口径 §11）：判据**读链头**，不读表里的「核对结果」列。
//
// 改之前读的是多维表格：`instanceRows()` 把该实例在**表里**的行拉出来看「核对结果」。
// 那条路有两个洞，都是"表 ≠ 链"时会真的把钱放出去：
//
//	· 有人把某行的「核对结果」改成「一致」（或那行本次同步根本没被重写）→ 全绿 → 自动通过；
//	· 有人**删掉**存疑行（删掉的行按规矩不再重建）→ 表里只剩干净行 → 也全绿。
//
// 现在改成拿本地库自己算：`planRows(inst)` 只用 submission + evidence 算判定，
// 表里那些行说什么、还在不在，都不影响这个闸门。
//
// 副作用（是有意为之）：管理员删掉一行**不会**让这单变得"干净" —— 那行的毛病
// （重复报销/对不上）并没有因为删行而消失，仍然需要人处理。
func AutoApproveIfClean(ctx context.Context, cfg *config.Config, instanceCode string) error {
	if cfg.Dict.Triggers.AutoApproveWhenClean != nil && !*cfg.Dict.Triggers.AutoApproveWhenClean {
		return nil
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()

	insts, err := db.SyncInstanceOne(ctx, instanceCode)
	if err != nil {
		return fmt.Errorf("读本地库失败: %w", err)
	}
	if len(insts) == 0 {
		// 本地没有这单 → 不是我们审的，什么都不做（也绝不"因为读不到就放行"）。
		fmt.Printf("  ⊘ 实例 %s 本地库没有记录，不自动同意\n", short(instanceCode))
		return nil
	}
	rows := planRows(insts[0])
	if len(rows) == 0 {
		return nil
	}
	if clean, bad := rowsAllCleanLocally(rows); !clean {
		fmt.Printf("  ⊘ 实例 %s 本地判定有「%s」行，不自动通过审批\n", short(instanceCode), bad)
		return nil
	}

	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	appr, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok || appr.Code == "" {
		return fmt.Errorf("配置缺少 role=invoice_collect 的审批")
	}
	det, _, err := client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return fmt.Errorf("读实例详情: %w", err)
	}
	if !strings.EqualFold(det.Status, "PENDING") {
		fmt.Printf("  ⊘ 实例 %s 状态 %s，无需自动同意\n", short(instanceCode), det.Status)
		return nil
	}
	n := 0
	for _, t := range det.TaskList {
		if !strings.EqualFold(t.Status, "PENDING") {
			continue
		}
		if err := client.ApproveTask(ctx, appr.Code, instanceCode, t.UserID, t.ID,
			"自动通过（校验一致，无需人工）"); err != nil {
			// OR 节点：第一个同意后流程已结束，后面的任务会报错 —— 属正常，不当失败。
			if strings.Contains(err.Error(), "has ended") {
				break
			}
			return fmt.Errorf("自动同意任务 %s 失败: %w", short(t.ID), err)
		}
		n++
	}
	if n > 0 {
		fmt.Printf("  ✓ 实例 %s 本地判定全部一致 → 已自动同意审批（%d 个任务）\n", short(instanceCode), n)
	}
	return nil
}

// rowsAllCleanLocally 判断"本地算出来的这些行"能不能自动通过：全部「一致」且没有 problem。
//
// 单独抽出来是为了可测：这个函数**不看多维表格**，只看 planRows 的产物。
// 返回 (false, 那一行的判定) 时调用方就不放行。
func rowsAllCleanLocally(rows []plannedRow) (bool, string) {
	if len(rows) == 0 {
		return false, ""
	}
	for _, r := range rows {
		if r.Verdict != "一致" || r.Problem != "" {
			return false, r.Verdict
		}
	}
	return true, ""
}

// FinalizeApproved 在审批变成「已通过」时调用：
// 把该实例所有行的「人工审核」写为通过（覆盖此前的驳回），然后归档到「报销整合」。
func FinalizeApproved(ctx context.Context, cfg *config.Config, instanceCode string) error {
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	base, _ := cfg.Base(config.BaseReview)
	appToken := base.AppToken
	if appToken == "" {
		appToken = cfg.Feishu.Bitable.AppToken
	}
	rows, err := instanceRows(ctx, cfg, client, instanceCode)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Printf("  ⊘ 实例 %s 在核对表里没有行（可能还没同步）\n", short(instanceCode))
		return nil
	}
	pass := cfg.Dict.Rules.ReviewPass
	if pass == "" {
		pass = "通过"
	}
	header := cfg.Field(config.BaseReview, "human_review")
	// ★ 2026-10-05：顺手把「申请状态」也回写。原来它只在**提交那一刻**写一次，
	//   审批通过后表里永远显示"审批中"（用户报的第 4 个数据问题）。
	statusHeader := cfg.Field(config.BaseReview, "apply_status")
	approvedWord := store.StateWord("APPROVED")
	db, derr := store.Open(cfg.Paths.DB)
	if derr != nil {
		db = nil
	}
	if db != nil {
		defer db.Close()
	}
	for _, r := range rows {
		upd := map[string]any{header: pass}
		if statusHeader != "" && approvedWord != "" {
			upd[statusHeader] = approvedWord
		}
		if err := client.UpdateBitableRecord(ctx, appToken,
			cfg.Table(config.BaseReview, "review"), r.RecordID, upd); err != nil {
			return fmt.Errorf("回写人工审核失败 record=%s: %w", r.RecordID, err)
		}
		if db != nil {
			noteServiceWriteFields(ctx, db, cfg, r.RecordID, instanceCode, upd)
		}
	}
	// 本地库的申请状态也一起纠正（否则 refresh-meta / 重跑 sync 会把旧状态写回去）
	if db != nil {
		if err := db.SetSubmissionStatus(ctx, instanceCode, approvedWord); err != nil {
			fmt.Printf("  ⚠ 本地库状态回写失败: %v\n", err)
		}
	}
	fmt.Printf("  ✓ 实例 %s 审批通过 → %d 行标记「%s」（申请状态→%s）\n",
		short(instanceCode), len(rows), pass, approvedWord)

	// 归档（只收 人工审核=通过 且 未归档 的行；幂等）
	if err := RunArchive(ArchiveOptions{CfgPath: cfg.Path}); err != nil {
		return fmt.Errorf("归档失败: %w", err)
	}
	// ★ 若这张发票收集单是"采购派生"的 → 回写对应流水行「发票收集进度=已通过」
	if err := markInvoiceCollected(ctx, cfg, client, instanceCode); err != nil {
		fmt.Printf("  ⚠ 回写流水「发票收集进度」失败（可稍后重跑）: %v\n", err)
	}
	return nil
}

// instanceRows 取核对表里某个实例的全部行。
func instanceRows(ctx context.Context, cfg *config.Config, client *feishu.Client,
	instanceCode string) ([]existingRow, error) {

	base, _ := cfg.Base(config.BaseReview)
	appToken := base.AppToken
	tableID := cfg.Table(config.BaseReview, "review")
	if appToken == "" || tableID == "" {
		// 兼容旧配置
		appToken = cfg.Feishu.Bitable.AppToken
		tableID = cfg.Feishu.Bitable.Tables["submission"]
	}
	if appToken == "" || tableID == "" {
		return nil, fmt.Errorf("配置缺少核对表 base/table")
	}
	all, err := existingRows(ctx, cfg, client, appToken, tableID)
	if err != nil {
		return nil, err
	}
	var out []existingRow
	for _, r := range all {
		if r.Code == instanceCode {
			out = append(out, r)
		}
	}
	return out, nil
}

// MarkInvoiceCollected 是 markInvoiceCollected 的导出包装（供运维/测试命令调用）。
func MarkInvoiceCollected(ctx context.Context, cfg *config.Config, invoiceInstanceCode string) error {
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	return markInvoiceCollected(ctx, cfg, client, invoiceInstanceCode)
}

// SetLedgerProgress 直接改写某条流水行的「发票收集进度」（仅运维/测试用，服务自有列）。
func SetLedgerProgress(ctx context.Context, cfg *config.Config, ledgerRecordID, value string) error {
	base, ok := cfg.Base(config.BaseFlow)
	tableID := cfg.Table(config.BaseFlow, "ledger")
	header := cfg.Field("ledger", "invoice_progress")
	if !ok || tableID == "" || header == "" {
		return fmt.Errorf("配置缺少 flow.ledger / invoice_progress")
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	return client.UpdateBitableRecord(ctx, base.AppToken, tableID, ledgerRecordID,
		map[string]any{header: value})
}
