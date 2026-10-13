// remind.go —— 周期性提醒（用户 2026-10-05 要求「每 7 天」）。
//
// 两件事，互不依赖：
//
//	① 发票收集单停在**待提交**（服务代建 + 退回到发起人，等本人补齐附件再提交）
//	   → 提醒**该单的提交人**：还缺发票 / 订单截图 / 付款记录里的哪几样，并附深链。
//	② 收支表里**不是服务写的那行**（「登记人」≠ 财务插件）缺字段
//	   → 汇总提醒责任人（配置里的 ledger_recipient_user_id）。
//
// 为什么看「登记人」而不是"本地库里有没有"：这两者几乎重合，但「登记人」是人在表里
// 直接看得见的判据 —— 用户就是这么描述这条规则的（"登记人≠财务插件"）。
// 插件的身份优先取配置；没配就从上一次判断过的、服务确实写过的行里**学**一次。
//
// 节律（都存在本地库，重启不重置）：
//
//	同一目标（发票实例 / 流水行）interval 天内只提醒一次；
//	发票单还要满足"至少挂了 min_age 天"，免得代建当天就催。
package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// RemindOptions 是一次提醒运行的入参。
type RemindOptions struct {
	CfgPath string
	// DryRun 为真时只打印计划，不发消息、不写留痕。
	DryRun bool
	// Force 为真时忽略"interval 天内已提醒过 / 不足 min_age 天"的限制（人工补跑用）。
	Force bool
	// OnlyInvoices / OnlyLedger 只跑其中一半（调试与分步上线用）。
	OnlyInvoices bool
	OnlyLedger   bool
	// ToUserID 非空时，把**发票待提交提醒**改发给这个 user_id（而不是该单的提交人），
	// 并且**不写提醒留痕** —— 真实提醒的节律（同一单 7 天一次）不受影响。
	//
	// 用途：本机自测"这条通知长什么样"（用户 2026-10-13 要求）。
	// ★ 自测务必配 LimitPerKind=1，否则会把所有候选都发到自己这里。
	ToUserID string
	// LimitPerKind > 0 时，发票提醒最多发这么多条（防自测刷屏）。0 = 不限。
	LimitPerKind int
	// Now 便于测试注入时间；零值 = time.Now()。
	Now time.Time
}

// RemindResult 是运行摘要。
type RemindResult struct {
	InvoiceCandidates int
	InvoiceSent       int
	LedgerCandidates  int
	LedgerRows        int
	LedgerSent        int
	Failed            int
}

// invoiceWaiting 是"停在待提交"的一张发票单。
type invoiceWaiting struct {
	Code      string
	Serial    string
	Submitter string // 该提交的人（START 节点待办的 user_id）
	StartMS   int64
	AgeDays   int
	Missing   []string // 缺哪些附件
	Applink   string
}

// RunRemind 执行一次提醒。返回摘要（调用方决定怎么记录/展示）。
func RunRemind(ctx context.Context, opts RemindOptions) (*RemindResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	p := opts.CfgPath
	if p == "" {
		f, err := config.FindConfigFile()
		if err != nil {
			return nil, err
		}
		p = f
	}
	cfg, err := config.Load(p)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return nil, fmt.Errorf("打开本地库 %s: %w", cfg.Paths.DB, err)
	}
	defer db.Close()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	res := &RemindResult{}
	interval := cfg.RemindInterval()

	if !opts.OnlyLedger {
		if err := remindInvoices(ctx, cfg, client, db, opts, now, interval, res); err != nil {
			// 一半失败不影响另一半：这是个周期任务，下一轮还会来
			fmt.Printf("⚠ 发票提醒失败（下一轮重试）: %v\n", err)
		}
	}
	if !opts.OnlyInvoices {
		if err := remindLedger(ctx, cfg, client, db, opts, now, interval, res); err != nil {
			fmt.Printf("⚠ 流水表提醒失败（下一轮重试）: %v\n", err)
		}
	}

	if !opts.DryRun {
		_ = db.SetTaskLastRun(ctx, "remind",
			fmt.Sprintf("invoice=%d/%d ledger=%d/%d fail=%d",
				res.InvoiceSent, res.InvoiceCandidates, res.LedgerSent, res.LedgerRows, res.Failed))
	}
	fmt.Printf("\n汇总：发票候选 %d → 发了 %d；流水缺字段 %d 行 → 发了 %d 条汇总；失败 %d\n",
		res.InvoiceCandidates, res.InvoiceSent, res.LedgerRows, res.LedgerSent, res.Failed)
	if opts.DryRun {
		fmt.Println("（dry-run：没有发消息、没有写留痕）")
	}
	return res, nil
}

// ────────────────────────── ① 发票待提交 ──────────────────────────

func remindInvoices(ctx context.Context, cfg *config.Config, c *feishu.Client, db *store.DB,
	opts RemindOptions, now time.Time, interval time.Duration, res *RemindResult) error {

	inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect)
	if !ok || inv.Code == "" {
		return fmt.Errorf("配置里没有 role=invoice_collect 的审批")
	}
	lookback := cfg.RemindLookback()
	minAge := cfg.RemindMinAge()

	// 审批实例查询单次最多 30 天 → 按 30 天切窗回看
	var items []feishu.InstanceSearchItem
	for from := now.Add(-lookback); from.Before(now); from = from.AddDate(0, 0, 30) {
		to := from.AddDate(0, 0, 30)
		if to.After(now) {
			to = now
		}
		batch, err := c.QueryInstances(ctx, feishu.InstanceQueryRequest{
			ApprovalCode: inv.Code, From: from, To: to, UserIDType: "user_id"})
		if err != nil {
			return err
		}
		items = append(items, batch...)
	}
	fmt.Printf("发票收集：近 %d 天共 %d 个实例\n", int(lookback.Hours()/24), len(items))

	var waiting []invoiceWaiting
	for _, it := range items {
		if !strings.EqualFold(it.Instance.Status, "PENDING") {
			continue
		}
		det, _, err := c.GetInstanceDetail(ctx, it.Instance.Code)
		if err != nil {
			continue
		}
		submitter, ageMS := pendingSubmitter(det)
		if submitter == "" {
			continue // 不是"等提交"，而是在审批人手里
		}
		missing, err := missingInvoiceAttachments(cfg, det)
		if err != nil || len(missing) == 0 {
			continue // 三样都齐了，只等审批，不该催提交人
		}
		age := now.Sub(time.UnixMilli(ageMS))
		if ageMS == 0 {
			age = 0
		}
		waiting = append(waiting, invoiceWaiting{
			Code: it.Instance.Code, Serial: it.Instance.SerialID, Submitter: submitter,
			StartMS: ageMS, AgeDays: int(age.Hours() / 24), Missing: missing,
			Applink: buildApprovalApplink(cfg, it.Instance.Code),
		})
	}
	sort.Slice(waiting, func(i, j int) bool { return waiting[i].StartMS < waiting[j].StartMS })

	attempts := 0
	for _, w := range waiting {
		due := opts.Force || now.Sub(time.UnixMilli(w.StartMS)) >= minAge
		if !due {
			fmt.Printf("  · %s（%s）挂了 %d 天，未到 %d 天，先不催\n",
				w.Serial, short(w.Code), w.AgeDays, int(minAge.Hours()/24))
			continue
		}
		done, err := db.RemindedWithin(ctx, store.ReminderInvoiceWaiting, w.Code, interval)
		if err != nil {
			return err
		}
		if done && !opts.Force {
			fmt.Printf("  · %s（%s）%d 天内已提醒过，跳过\n", w.Serial, short(w.Code), int(interval.Hours()/24))
			continue
		}
		res.InvoiceCandidates++
		text := invoiceRemindText(w)
		to := remindRecipient(opts, w.Submitter)
		if opts.ToUserID != "" {
			fmt.Printf("  → [自测] 发给 %s（原文收件人 %s）：%s（缺 %s）\n",
				to, w.Submitter, w.Serial, strings.Join(w.Missing, "/"))
		} else {
			fmt.Printf("  → 提醒 %s：%s（缺 %s）\n", to, w.Serial, strings.Join(w.Missing, "/"))
		}
		if opts.DryRun {
			fmt.Printf("     正文：%s\n", strings.ReplaceAll(text, "\n", " / "))
			continue
		}
		attempts++
		if err := sendWithAdminFallback(ctx, cfg, c, to, text,
			fmt.Sprintf("发票收集单 %s（%s）还缺 %s，请提醒他补齐后提交：\n%s",
				w.Serial, short(w.Code), strings.Join(w.Missing, "/"), w.Applink)); err != nil {
			res.Failed++
		} else {
			res.InvoiceSent++
			// ★ 自测（-to）**不写留痕**：否则这单在真实周期里会被当成"已提醒过"而跳过，
			//   等于自测把真正的提醒吃掉了。
			if opts.ToUserID == "" {
				_ = db.RecordReminder(ctx, store.Reminder{
					Kind: store.ReminderInvoiceWaiting, Target: w.Code,
					Subject: w.Serial, Detail: "缺 " + strings.Join(w.Missing, "/"),
				})
			}
		}
		if opts.LimitPerKind > 0 && attempts >= opts.LimitPerKind {
			fmt.Printf("  · 已发/试发 %d 条（-limit %d），到此为止\n", attempts, opts.LimitPerKind)
			break
		}
	}
	return nil
}

// remindRecipient 决定这条发票提醒发给谁。
//
// 默认发给**该单的提交人**（该催谁就催谁）；带 ToUserID 时一律改发给指定的人，
// 只用于自测"通知长什么样"（不写留痕，见 RemindOptions.ToUserID）。
func remindRecipient(opts RemindOptions, submitter string) string {
	if opts.ToUserID != "" {
		return opts.ToUserID
	}
	return submitter
}

// pendingSubmitter 判断这张单是不是"等提交"，并给出该提交的人与实例发起时间。
//
// 判据：有一个 **PENDING 且挂在 START（节点名"提交"）** 的任务 —— 这正是
// "退回到发起人"之后的状态（见 pipeline.createInvoiceDraft 的 rollback_to_start）。
// 审批人手里的单子 PENDING 任务在审批节点上，不算。
func pendingSubmitter(det *feishu.InstanceDetail) (userID string, startMS int64) {
	if det == nil {
		return "", 0
	}
	if det.StartTime != "" {
		var n int64
		if _, err := fmt.Sscanf(det.StartTime, "%d", &n); err == nil {
			startMS = n
		}
	}
	for _, t := range det.TaskList {
		if !strings.EqualFold(t.Status, "PENDING") {
			continue
		}
		if t.Type == "START" || t.NodeName == "提交" {
			return t.UserID, startMS
		}
	}
	return "", startMS
}

// missingInvoiceAttachments 返回这张发票单还缺哪几个附件（按表单控件名字）。
//
// 只看"该有的三样"：发票 / 订单截图 / 付款记录。
// ★ 特意不把"付款记录"当成无条件必填：表单自己写着"流动资金和老师垫付不需要付款记录"，
// 但**表单里没有"资金来源"这一项的判断**时宁可按缺处理（提醒里说清"若为流动资金可忽略"），
// 因为漏了发票才是真问题。
func missingInvoiceAttachments(cfg *config.Config, det *feishu.InstanceDetail) ([]string, error) {
	if det == nil {
		return nil, nil
	}
	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return nil, err
	}
	has := map[string]bool{}
	fundSource := ""
	for _, w := range ws {
		name := w.Name
		switch {
		case strings.Contains(name, "发票"):
			has["发票"] = len(w.AttachmentURLs()) > 0
		case strings.Contains(name, "订单"):
			has["订单截图"] = len(w.AttachmentURLs()) > 0
		case strings.Contains(name, "付款"):
			has["付款记录"] = len(w.AttachmentURLs()) > 0
		case strings.Contains(name, "资金来源"):
			fundSource = jsonRawToString(w.Value)
		}
	}
	var missing []string
	for _, k := range []string{"发票", "订单截图", "付款记录"} {
		if !has[k] {
			missing = append(missing, k)
		}
	}
	// 「流动资金 / 老师垫付」按表单口径本来就不需要付款记录 → 不算缺
	if containsStr(missing, "付款记录") &&
		(strings.Contains(fundSource, "流动资金") || strings.Contains(fundSource, "老师垫付")) {
		missing = removeStr(missing, "付款记录")
	}
	return missing, nil
}

func invoiceRemindText(w invoiceWaiting) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【发票收集提醒】这张发票收集单还差材料，麻烦补齐后提交：\n")
	fmt.Fprintf(&b, "单号：%s\n", orDash(w.Serial))
	fmt.Fprintf(&b, "还缺：%s\n", strings.Join(w.Missing, " / "))
	if containsStr(w.Missing, "付款记录") {
		fmt.Fprintf(&b, "（若这笔是「流动资金」或「老师垫付」，付款记录可以不管）\n")
	}
	fmt.Fprintf(&b, "打开补齐：%s\n", w.Applink)
	fmt.Fprintf(&b, "提示：它显示「审批中」是正常的（= 退回发起人待重提）。"+
		"请在飞书「待办」里点开这张单 → 补附件 → 点**「提交」**；"+
		"别点「再次提交」——那会另开一张新单。")
	return b.String()
}

// ────────────────────────── ② 收支表缺字段 ──────────────────────────

// ledgerGapRow 是一行"缺字段"的流水。
type ledgerGapRow struct {
	RecordID string
	Note     string
	Amount   string
	Group    string
	Missing  []string
}

// remindLedger 检查"不是服务写的"流水行，缺字段就汇总提醒责任人。
func remindLedger(ctx context.Context, cfg *config.Config, c *feishu.Client, db *store.DB,
	opts RemindOptions, now time.Time, interval time.Duration, res *RemindResult) error {

	base, ok := cfg.Base(config.BaseFlow)
	if !ok || base.AppToken == "" {
		return fmt.Errorf("配置缺少 bases.flow")
	}
	tbl := cfg.Table(config.BaseFlow, "ledger")
	if tbl == "" {
		return fmt.Errorf("配置缺少 bases.flow.tables.ledger")
	}
	recs, err := c.SearchBitableRecordsAll(ctx, base.AppToken, tbl, feishu.SearchOptions{PageSize: 500})
	if err != nil {
		return err
	}
	fmt.Printf("收支表：%d 行\n", len(recs))

	known, err := db.KnownLedgerRecordIDs(ctx)
	if err != nil {
		return err
	}
	appID, err := financeIdentity(ctx, cfg, c, known, recs)
	if err != nil {
		return err
	}
	if appID == "" {
		return fmt.Errorf("认不出「登记人」里的插件身份（配置 remind.finance_open_id 或让服务写过一行）")
	}
	fmt.Printf("  · 插件身份（登记人）= %s；本地库认得 %d 个 record_id\n", appID, len(known))

	var byRow []ledgerGapRow
	skippedFresh := 0
	for _, r := range recs {
		who := personIDOf(r.Fields[cfg.Field("ledger", "registrant")])
		if who == "" {
			continue // 读不到登记人，不管（宁可漏，不可乱催）
		}
		// "不是服务写的行" = 「登记人」不是插件 **或** 本地库压根不认得这个 record_id。
		//
		// ★ 为什么要加后半句（用户 2026-10-05 定）：服务一旦往某行写过任何一个单元格，
		//   「登记人」（修改人字段）就变成插件了 —— 光看它会把"只是被我们碰过"的手工行
		//   洗白（例如把 3 行项目组同步成采购申请表的值之后，那 3 行仍然缺截图，
		//   却会掉出扫描范围）。本地库差异对"这行是不是服务建的"这个本意更稳。
		if _, inDB := known[r.RecordID]; who == appID && inDB {
			continue
		}
		missing := missingLedgerFields(cfg, r.Fields)
		if len(missing) == 0 {
			continue
		}
		done, err := db.RemindedWithin(ctx, store.ReminderLedgerGap, r.RecordID, interval)
		if err != nil {
			return err
		}
		if done && !opts.Force {
			skippedFresh++
			continue
		}
		byRow = append(byRow, ledgerGapRow{
			RecordID: r.RecordID,
			Note:     textOfField(r.Fields[cfg.Field("ledger", "note")]),
			Amount:   strVal(r.Fields[cfg.Field("ledger", "amount")]),
			Group:    textOfField(r.Fields[cfg.Field("ledger", "group")]),
			Missing:  missing,
		})
	}
	res.LedgerRows = len(byRow)
	if skippedFresh > 0 {
		fmt.Printf("  · %d 行在 %d 天内提醒过，跳过\n", skippedFresh, int(interval.Hours()/24))
	}
	if len(byRow) == 0 {
		fmt.Println("  ✓ 没有需要提醒的流水行")
		return nil
	}
	sort.Slice(byRow, func(i, j int) bool { return byRow[i].RecordID < byRow[j].RecordID })

	to := cfg.Remind.LedgerRecipientUserID
	if to == "" {
		to = cfg.Feishu.AdminUserID
	}
	if to == "" {
		return fmt.Errorf("没有收件人（配 remind.ledger_recipient_user_id 或 feishu.admin_user_id）")
	}
	text := ledgerRemindText(cfg, byRow)
	fmt.Printf("  → 汇总提醒 %s：%d 行缺字段\n", to, len(byRow))
	if opts.DryRun {
		fmt.Printf("     正文：\n%s\n", indent(text, "     "))
		return nil
	}
	if err := sendWithAdminFallback(ctx, cfg, c, to, text,
		fmt.Sprintf("收支表有 %d 行缺字段，请核对（table %s）", len(byRow), tbl)); err != nil {
		res.Failed++
		return nil
	}
	res.LedgerSent = 1
	for _, row := range byRow {
		_ = db.RecordReminder(ctx, store.Reminder{
			Kind: store.ReminderLedgerGap, Target: row.RecordID,
			Subject: trimNote(row.Note), Detail: "缺 " + strings.Join(row.Missing, "/"),
		})
	}
	return nil
}

// missingLedgerFields 判断一行流水缺了哪些**必填**列。
//
// 口径（用户 2026-10-05 选定）：核心列 + 付款/收款截图。
//
//	核心列：收支方向 / 🔗 金额 / 🔗 备注 / 关联人
//	附件　：🔗 付款/收款截图
//
// 特意**不检查**的：
//   - 「🔗 发生日期」：全表 30/30 都没填（连服务写的行也没有），检查它只会刷屏；
//   - 「🔗 科目 / 去向」「🔗 项目组」：收入/本金行**本来就该为空**（"类型二选一"口径）。
func missingLedgerFields(cfg *config.Config, f map[string]json.RawMessage) []string {
	F := func(k string) string { return cfg.Field("ledger", k) }
	var missing []string
	if textOfField(f[F("direction")]) == "" {
		missing = append(missing, "收支方向")
	}
	if strVal(f[F("amount")]) == "" {
		missing = append(missing, "金额")
	}
	if textOfField(f[F("note")]) == "" {
		missing = append(missing, "备注")
	}
	if personIDOf(f[F("related_user")]) == "" {
		missing = append(missing, "关联人")
	}
	if len(attachmentTokens(f[F("screenshots")])) == 0 {
		missing = append(missing, "付款/收款截图")
	}
	return missing
}

func ledgerRemindText(cfg *config.Config, rows []ledgerGapRow) string {
	max := cfg.Remind.MaxRowsPerMessage
	if max <= 0 {
		max = 30
	}
	var b strings.Builder
	fmt.Fprintf(&b, "【流水表缺字段提醒】共 %d 行需要补（这些行不是财务插件写的）：\n", len(rows))
	shown := rows
	more := 0
	if len(shown) > max {
		more = len(shown) - max
		shown = shown[:max]
	}
	for i, r := range shown {
		fmt.Fprintf(&b, "%d. %s｜%s｜%s 元 → 缺 %s\n",
			i+1, trimNote(r.Note), orDash(r.Group), orDash(r.Amount), strings.Join(r.Missing, "、"))
	}
	if more > 0 {
		fmt.Fprintf(&b, "…还有 %d 行，详见表格。\n", more)
	}
	return b.String()
}

// financeIdentity 认「登记人」列里代表服务/财务插件的那个身份（open_id）。
//
// 顺序：配置 → 从"服务确实写过的行"里学一次（本地库的 purchase_sync / flow_register
// 记着哪些 record_id 是服务写的）。学到就打印出来，方便人核对。
func financeIdentity(ctx context.Context, cfg *config.Config, c *feishu.Client,
	known map[string]string, recs []feishu.BitableRecord) (string, error) {

	if v := strings.TrimSpace(cfg.Remind.FinanceOpenID); v != "" {
		return v, nil
	}
	field := cfg.Field("ledger", "registrant")
	for _, r := range recs {
		if _, ok := known[r.RecordID]; !ok {
			continue
		}
		if id := personIDOf(r.Fields[field]); id != "" {
			fmt.Printf("  · 从服务写过的行 %s 学到插件身份：%s（建议写进 remind.finance_open_id）\n",
				r.RecordID, id)
			return id, nil
		}
	}
	return "", nil
}

// ────────────────────────── 小工具 ──────────────────────────

// personIDOf 取人员单元格里第一个人的 id（多维表格默认给 open_id）。
func personIDOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var arr []struct {
		ID     string `json:"id"`
		OpenID string `json:"open_id"`
	}
	if json.Unmarshal(raw, &arr) != nil || len(arr) == 0 {
		return ""
	}
	if arr[0].ID != "" {
		return arr[0].ID
	}
	return arr[0].OpenID
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func removeStr(list []string, s string) []string {
	out := list[:0]
	for _, x := range list {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

func indent(s, pad string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := range lines {
		lines[i] = pad + lines[i]
	}
	return strings.Join(lines, "\n")
}
