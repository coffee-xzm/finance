// sync 把本地库里的抽取结果写进飞书多维表格「报销核对」表。
//
// 三条硬约束（都是实测/需求逼出来的，改之前先读这里）：
//
//  1. **一行 = 一张发票**（不是一条审批实例）。需求原话："一张发票一行"。
//     所以一条审批实例可以有 0..N 行；行与行的幂等键是「审批实例号 + 发票号码」。
//     旧的幂等键只有「审批实例号」，一单多票时第二张票会覆盖第一张。
//
//  2. 数据来源是**本地 SQLite**，不是 manifest.jsonl。
//     后者每次 extract 都被 os.Create **截断**，常驻服务一次只处理一个实例，
//     那个文件里永远只剩最后一个实例 —— 拿它当同步来源会漏掉其余全部。
//
//  3. 图片走**附件字段**（长期有效、可内联预览）。
//     审批附件的下载 URL 只签 24 小时，存成超链接第二天就点不开。
//
// 用法：
//
//	go run ./cmd/sync                 # 写全部
//	go run ./cmd/sync -dry-run        # 只打印
//	go run ./cmd/sync -update         # 已存在的行就地更新（保留人改的字段）
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// 人改的字段：更新时**绝不覆盖**。
// humanFields 是人改的字段：更新时绝不覆盖（字段名来自 config 字典）。
func humanFields(cfg *config.Config) []string {
	return []string{
		cfg.Field(config.BaseReview, "human_review"),
		cfg.Field(config.BaseReview, "review_note"),
		cfg.Field(config.BaseReview, "archived"),
	}
}

// rowSep 是幂等键的分隔符。用不可见字符，避免发票号码里出现分隔符造成歧义。
const rowSep = "\x1f"

// rowKey 是"一行"的幂等键：审批实例号 + 发票号码。
//
// 发票号码为空时退化成只用实例号 —— 那种行是"没读到发票"的兜底行，
// 一条实例只该有一条。
func rowKey(instanceCode, invoiceNo string) string {
	return strings.TrimSpace(instanceCode) + rowSep + strings.TrimSpace(invoiceNo)
}

func RunSync(opts SyncOptions) error {
	cfgPath, limit, dryRun, update := opts.CfgPath, opts.Limit, opts.DryRun, opts.Update
	if opts.Recheck {
		return runRecheck(cfgPath, dryRun)
	}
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
	base, _ := cfg.Base(config.BaseReview)
	appToken := base.AppToken
	tableID := cfg.Table(config.BaseReview, "review")
	if appToken == "" || tableID == "" {
		appToken = cfg.Feishu.Bitable.AppToken
		tableID = cfg.Feishu.Bitable.Tables["submission"]
	}
	if appToken == "" || tableID == "" {
		return fmt.Errorf("配置缺少核对表 base/table")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// ── 数据来源：本地库 ──
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	insts, err := db.SyncInstances(ctx, limit)
	if opts.Only != "" {
		insts, err = db.SyncInstanceOne(ctx, opts.Only)
	}
	if err != nil {
		return fmt.Errorf("读本地库失败: %w", err)
	}
	if len(insts) == 0 {
		return fmt.Errorf("本地库里没有实例（先跑 extract / 或服务还没收到审批）")
	}

	// 预演一遍分组，好把"要写多少行"提前告诉人。
	plans := make([][]plannedRow, len(insts))
	totalRows := 0
	for i, inst := range insts {
		plans[i] = planRowsWith(cfg, inst)
		totalRows += len(plans[i])
	}
	fmt.Printf("本地库 %d 个实例 → %d 行（一张发票一行）→ %s\n", len(insts), totalRows, tableID)
	if dryRun {
		fmt.Println("（dry-run：不写入）")
	}
	fmt.Println()

	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	existing, err := existingRows(ctx, cfg, client, appToken, tableID)
	if err != nil {
		return fmt.Errorf("读取已有记录失败: %w", err)
	}
	byKey := map[string]existingRow{}
	present := map[string]bool{} // 表里现存的 record_id（判"人删了"用，见 migrations/0014）
	for _, r := range existing {
		byKey[rowKey(r.Code, r.InvoiceNo)] = r
		present[r.RecordID] = true
	}
	fmt.Printf("表中已有 %d 条\n\n", len(existing))

	obs := &ReviewRowObserver{DB: db, Cfg: cfg, Quiet: true}

	var created, updated, skipped, failed, keptDeleted int
	for i, inst := range insts {
		code := inst.Sub.InstanceCode
		rows := plans[i]
		createdBefore := created

		// ★ 管理员手工删掉的行 = 有问题、不用填的行（2026-10-16 用户口径）。
		//
		// 本地库只知道自己有这单，分不清"表里那行被人删了"和"当初就没写成功"；
		// review_record_ids 记着我们写过的行，于是：有历史 id 而表里一个都不在 → 人删的。
		// 不再重建（把 review_record_ids 清空即可恢复）。
		adminDeleted := reviewRowsDeleted(inst.Sub.ReviewRecordIDs, present)

		// 流水侧付款截图：本实例按需取一次（见 ledgerpay.go）
		var ledgerPay []ledgerPaySource
		ledgerTried := false

		// 本实例在表里"现在活着"的行：旧 id 还活着要留着，新写/新建的继续追加。
		ids := make([]string, 0, len(inst.Sub.ReviewRecordIDs)+len(rows))
		seenID := map[string]bool{}
		keep := func(id string) {
			if id != "" && !seenID[id] {
				seenID[id] = true
				ids = append(ids, id)
			}
		}
		for _, id := range inst.Sub.ReviewRecordIDs {
			if present[id] {
				keep(id)
			}
		}

		// 旧表里"只有实例号、没有发票号码"的行：接管给本实例的**第一行**，
		// 免得升级后凭空多出一行重复记录。
		legacy, hasLegacy := byKey[rowKey(code, "")]

		for n, row := range rows {
			recID := ""
			var old existingRow
			if r, ok := byKey[rowKey(code, row.InvoiceNo)]; ok {
				recID, old = r.RecordID, r
			} else if n == 0 && hasLegacy && !legacy.Taken {
				recID, old = legacy.RecordID, legacy
				legacy.Taken = true
				byKey[rowKey(code, "")] = legacy
			}
			// ★ 对账：表里现值 vs 链头 —— 不一样就是人在多维表格里改过（写链留痕，不回写表）。
			if obs != nil && recID != "" {
				if _, err := obs.Observe(ctx, recID, code, old.Fields); err != nil {
					fmt.Printf("  ⚠ %s 对账留痕失败（不影响同步）: %v\n", short(code), err)
				}
			}

			if recID == "" && adminDeleted {
				// 人删过的实例：不补行（每一行都别补），但还是把状态说清楚。
				keptDeleted++
				fmt.Printf("  ⊘ %s #%d 核对行已被人工删除 → 不再重建（要恢复请清空本地 review_record_ids）\n",
					short(code), row.GroupIdx)
				continue
			}
			keep(recID)

			if recID != "" && !update {
				skipped++
				continue
			}
			fields, err := buildRowFields(ctx, cfg, client, appToken, row, dryRun)
			if err != nil {
				failed++
				fmt.Printf("  ✗ %s #%d 组装失败: %v\n", short(code), row.GroupIdx, err)
				continue
			}

			// ★ 付款记录的第二条来源：**流水侧**（用户 2026-10-16 口径：
			//   「这种要从流水表、流水收集同步」）。
			//   本行没有付款证据时，去收支表「🔗 付款/收款截图」/ 流水登记单「转账截图」
			//   取图填进这一格（见 ledgerpay.go）。写完交给下面的 blankOnly：
			//   格子里已经有图 → 不会覆盖。
			//
			// ★ 2026-10-16 用户口径（第二条）：「流水中有付款记录的，都要同步到发票表中」
			//   → **不再限于单行实例**。原来只在 row.OnlyRow 时补，理由是"多行时图分不清
			//   属于哪张票"；那条理由对**表单附件**成立（一张票的图可能是别的票的），
			//   但对**流水侧**不成立：一笔采购在收支表里就是那一行付款，是整笔采购的
			//   付款凭证 → 它的每一张发票行都该看到同一批图。
			paymentHdr := cfg.Field(config.BaseReview, "payment_att")
			if paymentHdr != "" {
				if _, has := fields[paymentHdr]; !has {
					if !ledgerTried {
						ledgerTried = true
						ledgerPay = findLedgerPay(ctx, cfg, client, db, PayQueryOf(inst.Sub))
					}
					if len(ledgerPay) > 0 && dryRun {
						fmt.Printf("  ⊕ %s（dry-run）流水侧有 %d 张付款截图可补（%s）\n",
							short(code), len(ledgerPay), ledgerPay[0].Why)
					} else if len(ledgerPay) > 0 {
						if toks := copyLedgerPayments(ctx, client,
							cfg.Table(config.BaseFlow, "ledger"), appToken, ledgerPay); len(toks) > 0 {
							fields[paymentHdr] = toks
							fmt.Printf("  ⊕ %s 付款记录从流水侧补 %d 张（%s）\n",
								short(code), len(toks), ledgerPay[0].Why)
						}
					}
				}
			}
			if recID != "" {
				// 保留人已做出的判断（通过/驳回），绝不覆盖。
				for _, k := range humanFields(cfg) {
					delete(fields, k)
				}
				// ★ 差异说明里可能带着 notify 打的「已通知」标记 —— 不能抹掉。
				//   抹掉的后果是每同步一次就重新私信打扰一次。
				if strings.Contains(old.Note, notifiedMark) {
					if s, _ := fields[cfg.Field(config.BaseReview, "explain")].(string); !strings.Contains(s, notifiedMark) {
						fields[cfg.Field(config.BaseReview, "explain")] = strings.TrimSpace(s + " " + notifiedMark)
					}
				}
				// 本次算出来的判定与说明（blankOnly 之后可能被剔掉，所以先抓下来）
				verdictHdr := cfg.Field(config.BaseReview, "verdict")
				explainHdr := cfg.Field(config.BaseReview, "explain")
				newVerdict, _ := fields[verdictHdr].(string)
				newExplain, _ := fields[explainHdr].(string)
				// ★ 只填空单元格：目标单元格已有值 → 不写。
				//   顺带解决了两个老毛病：附件不再每次重传；已归档不会被写回 false。
				fields = blankOnly(cfg, old.Fields, fields, serviceOwnedSet(cfg))
				// ★ 「核对结果」是**服务算出来的**结论（人表态的是「人工审核」/「审核备注」）：
				//   它不该被"只填空"锁死 —— 否则"代建单当时缺件 / 本人补齐后重抽"
				//   这一路永远改不掉表里的旧结论（实测 2026-10-16：材料齐了、表里还说缺件，
				//   而且它会一直挂在"需人工"里）。
				//   判定变了 → 差异说明一起改，免得出现"存疑 + 说明写着缺件"的自相矛盾；
				//   判定没变 → 差异说明按"只填空"（不抹掉人在里面留的字）。
				mergeVerdict(fields, old.Verdict, newVerdict, newExplain, verdictHdr, explainHdr)
				// 「人还没表态（空/待审）且该行核对一致」→ 自动通过。
				// 这就是 review.auto_pass_clean 的语义：没察觉到错误就不打扰人。
				if cfg.Review.AutoPass() && (old.Review == "" || old.Review == "待审") &&
					row.Verdict == "一致" && row.Problem == "" {
					fields[cfg.Field(config.BaseReview, "human_review")] = cfg.Dict.Rules.ReviewPass
				}
				if len(fields) == 0 {
					skipped++
					continue
				}
				if dryRun {
					fmt.Printf("  ~ %s #%d %s\n", short(code), row.GroupIdx, row.title())
					updated++
					continue
				}
				if err := client.UpdateBitableRecord(ctx, appToken, tableID, recID, fields); err != nil {
					failed++
					fmt.Printf("  ✗ %s #%d 更新失败: %v\n", short(code), row.GroupIdx, err)
					continue
				}
				updated++
				if obs != nil {
					written := map[string]json.RawMessage{}
					for k, v := range fields {
						if b, err := json.Marshal(v); err == nil {
							written[k] = b
						}
					}
					if err := obs.NoteServiceWrite(ctx, recID, code, written); err != nil {
						fmt.Printf("  ⚠ %s 记录服务写入失败: %v\n", short(code), err)
					}
				}
				fmt.Printf("  ~ %s #%d 已更新  %s\n", short(code), row.GroupIdx, row.title())
				continue
			}

			if dryRun {
				b, _ := json.Marshal(fields)
				fmt.Printf("  + %s #%d %s\n    %s\n\n", short(code), row.GroupIdx, row.title(), trunc(string(b), 260))
				created++
				continue
			}
			id, err := client.CreateBitableRecord(ctx, appToken, tableID, fields)
			if err != nil {
				failed++
				fmt.Printf("  ✗ %s #%d 写入失败: %v\n", short(code), row.GroupIdx, err)
				continue
			}
			created++
			keep(id)
			if obs != nil {
				written := map[string]json.RawMessage{}
				for k, v := range fields {
					if b, err := json.Marshal(v); err == nil {
						written[k] = b
					}
				}
				if err := obs.NoteServiceWrite(ctx, id, code, written); err != nil {
					fmt.Printf("  ⚠ %s 记录新建行失败: %v\n", short(code), err)
				}
			}
			fmt.Printf("  ✓ %s #%d record=%s  %s\n", short(code), row.GroupIdx, id, row.title())
		}

		// ★ 2026-11-09：这张发票单**第一次落表**（新行）时，把它在收支表对应流水行的
		//   「🔗 关联发票任务」写成本单号（超链接列，口径同「🔗 关联申请单ID」）。
		//   放在"提交后第一次同步"这个点上：与「发票收集进度」无关 —— 关联是关联，
		//   收齐状态由进度列自己表达。幂等（格子里已有单号就跳过）。
		if !dryRun && created > createdBefore {
			if res, ferr := fillLedgerInvoiceTask(ctx, cfg, client, db, code, false); ferr != nil {
				fmt.Printf("  ⚠ %s 写流水行「关联发票任务」失败（可跑 ledger-invoice 补）: %v\n",
					short(code), ferr)
			} else if res.Filled > 0 {
				fmt.Printf("  ⊕ %s 发票任务单号 %s → 流水 %d 行「关联发票任务」\n",
					short(code), res.Serial, res.Filled)
			}
		}

		// 记下"这单在表里现在有哪些行"：下次才知道"表里一行都不剩"是人删的
		// （见 migrations/0014）。
		if !dryRun && shouldStoreReviewIDs(adminDeleted, ids, inst.Sub.ReviewRecordIDs) {
			if err := db.SetReviewRecordIDs(ctx, code, ids); err != nil {
				fmt.Printf("  ⚠ %s 记录核对行 id 失败（下次可能误判为「人删了」）: %v\n", short(code), err)
			}
		}
	}

	fmt.Printf("\n完成：新增 %d，更新 %d，跳过 %d，失败 %d", created, updated, skipped, failed)
	if keptDeleted > 0 {
		fmt.Printf("（另有 %d 行因「核对行被人工删除」不再重建）", keptDeleted)
	}
	fmt.Println()
	return nil
}

// reviewRowsDeleted 判断"本地记着我们写过行、但表里一行都不剩" —— 那就是**人删的**。
//
// 用户口径（2026-10-16）：管理员手工删掉的行 = 有问题、不用填的行。
// 反过来"本地没有历史 id"表示当初没写成功（如 10-05 那批 UserFieldConvFail），
// 那种该补，不能当成"人删了"。
func reviewRowsDeleted(stored []string, present map[string]bool) bool {
	if len(stored) == 0 {
		return false
	}
	for _, id := range stored {
		if present[id] {
			return false // 还有活着的行 → 不是"整单被删"
		}
	}
	return true
}

// shouldStoreReviewIDs 判断要不要把"这单在表里现在有哪些行"写回本地库。
//
// ★ 人删过的实例**绝不能回写**：那时 ids 是空的，写下去就把"已删"标记抹掉，
// 下一次 sync 又把它建回来（实测踩到 —— 标记刚种上就被自己的 sync 清空）。
func shouldStoreReviewIDs(adminDeleted bool, ids, stored []string) bool {
	if adminDeleted {
		return false
	}
	return !sameStrings(ids, stored)
}

// sameStrings 比较两个 id 列表（顺序无关）。列表很短（一单几行），直接 O(n²)。
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		found := false
		for _, y := range b {
			if x == y {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ────────────────────────── 行规划 ──────────────────────────

// plannedRow 是**即将写进表的一行**：一张发票 + 它的订单/付款。
type plannedRow struct {
	Sub      store.Submission
	Group    *store.DocGroup // nil = 实例兜底行（没有分成任何组时）
	GroupIdx int             // 展示序号，从 1 开始；兜底行为 0
	// InvoiceNo 是幂等键的一半。优先取分组的发票号码，缺失时由发票证据兜底。
	InvoiceNo string

	InvoiceEvs []store.Evidence
	OrderEvs   []store.Evidence
	PaymentEvs []store.Evidence
	AllEvs     []store.Evidence // 兜底行用：整实例的全部图

	Verdict string // 一致 / 存疑 / 缺件
	Problem string // 非空 = 不能自动通过，必须人看
	Explain string // 给人看的差异说明（不含哈希/模型等技术细节）

	// Reject 非空 = 这一行的毛病**明确该退回发起人**（缺件 / 重复 / 购买方不符 / 多张发票）。
	// 「存疑」（金额对不上、配不上组）不设它 —— 那种单留给人审批。
	// 见 reviewflow.AutoDecide。
	Reject string

	// OnlyRow = 这个实例**只落一行**（= 整单只有一张发票）。
	//
	// ★ 用户 2026-10-13 口径：「多个明细都在一张发票上时，表格里只记录一行，
	// 多张付款记录与多张订单截图各放进一个格子中」。
	// 单行时不存在"这张图属于哪张票"的歧义，所以：
	//   · 没配进分组的订单/付款（Leftover）也一并挂到这一行（见 planRowsByGroup）；
	//   · 附件可以放心地按**表单附件**补齐（见 buildRowFields 的 OnlyRow 分支）。
	// 多行（一单多票）时绝不能这么做 —— 那会把别的票的图拉进来
	// （见 TestPlanRowsAttributesEvidencePerGroup 钉住的那次张冠李戴事故）。
	OnlyRow bool
}

func (r plannedRow) title() string {
	amt := "?"
	if r.Group != nil && r.Group.InvoiceTotalCent != nil {
		amt = yuan(*r.Group.InvoiceTotalCent)
	}
	return fmt.Sprintf("发票=%s %s元  %s", shortTail(r.InvoiceNo, 6), amt, r.Verdict)
}

// planRows 把一个实例拆成"一张发票一行"（不带配置：老调用点与单测的兼容入口）。
func planRows(inst store.SyncInstance) []plannedRow { return planRowsWith(nil, inst) }

// planRowsWith 是带配置的版本：除了分组判定，还叠加两类**该退回发起人**的毛病：
//
//  1. 购买方不是我们学校（见 buyerProblem）—— 票开错主体，重开才行；
//  2. 一张发票单里有多张发票（仅对 review.multi_invoice_reject_since 之后发起的实例）。
//
// 这两个标记只放进 plannedRow.Reject，不动「核对结果」的取值：表里仍按 存疑/缺件/重复
// 记录事实，退不退回由 reviewflow 的 AutoDecide 依 Reject 决定。
func planRowsWith(cfg *config.Config, inst store.SyncInstance) []plannedRow {
	rows := applyBuyerCheck(cfg, markDupRows(inst, planRowsByGroup(inst)))
	if len(rows) == 1 {
		rows[0].OnlyRow = true
	}
	if cfg != nil {
		if n, applicable := multiInvoiceCount(cfg, inst); applicable && n > 1 {
			reason := fmt.Sprintf("一张发票单只允许一张发票，本单识别到 %d 张", n)
			for i := range rows {
				rows[i].Reject = reason
				// 表里「核对结果」也要反映问题：不自动退回时（2026-11-23 起默认），
				// 若还写「一致」，审批人只看表会以为没问题。
				if rows[i].Verdict == "一致" || rows[i].Verdict == "" {
					rows[i].Verdict = "存疑"
				}
				rows[i].Problem = joinProblem(rows[i].Problem, reason)
				rows[i].Explain = explainRow(rows[i])
			}
		}
	}
	return rows
}

// applyBuyerCheck 逐行校验「购买方信息」。读不到 → 只标存疑（交人工），
// 读到了但对不上 → 标 Reject（退回发起人重开）。
func applyBuyerCheck(cfg *config.Config, rows []plannedRow) []plannedRow {
	if cfg == nil {
		return rows
	}
	for i := range rows {
		if len(rows[i].InvoiceEvs) == 0 {
			continue // 缺件行没有发票可校验
		}
		problem, hard := buyerProblem(cfg, rows[i].InvoiceEvs)
		if problem == "" {
			continue
		}
		rows[i].Problem = joinProblem(rows[i].Problem, problem)
		if hard {
			rows[i].Reject = problem
			// 购买方不符 = 明确的问题：表里别显示「一致」（不自动退回时全靠这一列提示人）。
			if rows[i].Verdict == "一致" || rows[i].Verdict == "" {
				rows[i].Verdict = "存疑"
			}
		}
		rows[i].Explain = explainRow(rows[i])
	}
	return rows
}

// multiInvoiceCount 返回本单识别到的发票张数，以及"多张发票即退回"这条规则是否适用于本单。
//
// 判据用实例发起时间（submission.start_time_ms）与配置的生效时刻比较：更早发起的实例
// 不追溯，仍按原来的"支付宝可多张发票"口径处理。
func multiInvoiceCount(cfg *config.Config, inst store.SyncInstance) (int, bool) {
	from, ok := cfg.Review.MultiInvoiceRejectFrom()
	if !ok || inst.Sub.StartTimeMS == nil {
		return 0, false
	}
	if time.UnixMilli(*inst.Sub.StartTimeMS).Before(from) {
		return 0, false
	}
	n := 0
	for _, e := range inst.Evidence {
		if e.Kind == "invoice" {
			n++
		}
	}
	if n < len(inst.Groups) {
		n = len(inst.Groups) // 证据缺失时以分组数兜底
	}
	return n, true
}

// dupProblem 用人话说明"为什么判重复"（首次提交它的实例是审计线索）。
func dupProblem(sub store.Submission) string {
	if sub.DupOwner != "" {
		return fmt.Sprintf("发票与已报销的单重复（同一张图首次来自 %s）", short(sub.DupOwner))
	}
	return "发票与已报销的单重复"
}

// markDupRows 把"本单被判重复报销"直接盖到每一行的核对结论上。
//
// ★ 2026-10-12 用户口径：「如果是审出了发票重复，对核对结果标记重复」。
//
//	抽取阶段已把判定落进本地库（submission.verdict=重复），这里只需要让它
//	盖过分组算出来的"缺件/存疑" —— 被拦下来的单本来就没有发票可匹配。
func markDupRows(inst store.SyncInstance, rows []plannedRow) []plannedRow {
	if !store.IsDuplicateVerdict(inst.Sub.Verdict) {
		return rows
	}
	for i := range rows {
		rows[i].Verdict = store.VerdictDuplicate
		rows[i].Problem = dupProblem(inst.Sub)
		rows[i].Reject = rows[i].Problem // 重复报销：明确该退回（不能重复报）
		rows[i].Explain = explainRow(rows[i])
	}
	return rows
}

func planRowsByGroup(inst store.SyncInstance) []plannedRow {
	idx := indexEvidence(inst.Evidence)

	// 实例级的毛病：形态不合规、或有单据没配上。
	// 需求：「在审的如果有任何不符合要求，或无法匹配的情况，进入报销核对表单」。
	instProblem := ""
	if inst.Sub.FormProblem != "" {
		instProblem = "提交形态不符合规定：" + inst.Sub.FormProblem
	}
	if n := len(inst.Sub.Leftover); n > 0 {
		instProblem = joinProblem(instProblem, leftoverProblem(inst.Sub.Leftover))
	}

	if len(inst.Groups) == 0 {
		// 兜底：一张发票都没分出来（没识别到、或完全配不上）。
		r := plannedRow{Sub: inst.Sub, AllEvs: inst.Evidence, Problem: instProblem}
		if !hasKind(inst.Evidence, "invoice") {
			r.Verdict = "缺件"
			r.Problem = joinProblem(r.Problem, "未识别到发票")
			// 没有发票 = 材料不全，让发起人补齐后重提（而不是等审批人拒）。
			r.Reject = "未识别到发票"
		} else {
			r.Verdict = "存疑"
			r.Problem = joinProblem(r.Problem, "识别到发票，但没能与订单/付款配成一组")
		}
		if inv := firstOfKind(inst.Evidence, "invoice"); inv != nil {
			r.InvoiceNo = inv.InvoiceNo
			r.InvoiceEvs = []store.Evidence{*inv}
		}
		r.Explain = explainRow(r)
		return []plannedRow{r}
	}

	out := make([]plannedRow, 0, len(inst.Groups))
	for i := range inst.Groups {
		g := &inst.Groups[i]
		r := plannedRow{
			Sub: inst.Sub, Group: g, GroupIdx: g.GroupIndex + 1,
			InvoiceNo:  g.InvoiceNo,
			InvoiceEvs: resolveOne(idx, g.InvoiceEv, g.InvoiceSlot),
			OrderEvs:   resolveMany(idx, g.OrderEvs, g.OrderSlots),
			PaymentEvs: resolveMany(idx, g.PaymentEvs, g.PaymentSlots),
		}
		// 分组的发票号码缺失时，用发票证据里的号码兜底。
		if r.InvoiceNo == "" && len(r.InvoiceEvs) > 0 {
			r.InvoiceNo = r.InvoiceEvs[0].InvoiceNo
		}
		switch {
		case !g.Matched:
			r.Verdict = "存疑"
			r.Problem = joinProblem(r.Problem, amountProblem(g))
		case instProblem != "":
			r.Verdict = "存疑"
			r.Problem = instProblem
		default:
			r.Verdict = "一致"
		}
		r.Explain = explainRow(r)
		out = append(out, r)
	}

	// ★ 整单只有一行（「多个明细都在一张发票上」）时：把**没配进分组的**订单/付款
	//   也挂到这一行。
	//
	// 用户 2026-10-13 口径：一张发票 + 多张订单截图 + 多张付款记录时，
	// 表里只记一行，多张订单/付款**各放进一个格子**。
	// 而分组是按"配对键 / 金额"做的：配不上的单据会进 Leftover，
	// 以前它们只体现在「差异说明」的一句话里 —— **图根本不会出现在表里**，
	// 人想看那张付款记录只能回审批单。单行时不存在归属歧义（这些单据都属于
	// 这唯一一张发票），所以一并挂上，并把说明改成人话。
	if len(out) == 1 {
		if lo := resolveMany(idx, inst.Sub.Leftover, nil); len(lo) > 0 {
			for _, e := range lo {
				switch {
				case e.Kind == "order", e.Slot == "订单截图":
					out[0].OrderEvs = append(out[0].OrderEvs, e)
				case e.Kind == "payment", e.Slot == "付款记录":
					out[0].PaymentEvs = append(out[0].PaymentEvs, e)
				}
			}
			out[0].OrderEvs = dedupEvidence(out[0].OrderEvs)
			out[0].PaymentEvs = dedupEvidence(out[0].PaymentEvs)
			soft := fmt.Sprintf("有 %d 份订单/付款没能按单号或金额配对（图已一并放进本行格子，请人工核对）",
				len(lo))
			if strings.Contains(out[0].Problem, leftoverProblem(inst.Sub.Leftover)) {
				out[0].Problem = strings.Replace(out[0].Problem,
					leftoverProblem(inst.Sub.Leftover), soft, 1)
			} else {
				out[0].Problem = joinProblem(out[0].Problem, soft)
			}
			// 有单据没配上 = 不能自动通过（保持存疑），只是不再让人"看不到图"。
			out[0].Verdict = "存疑"
			out[0].Explain = explainRow(out[0])
		}
	}
	return out
}

// leftoverProblem 是"有 N 份单据没配上"的原始描述（多行实例的差异说明里用这句）。
func leftoverProblem(refs []string) string {
	if len(refs) == 0 {
		return ""
	}
	return fmt.Sprintf("有 %d 份单据没能配到任何发票（%s）", len(refs), strings.Join(refs, "、"))
}

// amountProblem 用人话描述"发票与支撑单据对不上"。
func amountProblem(g *store.DocGroup) string {
	if g.InvoiceTotalCent == nil || g.SupportTotalCent == nil {
		return "发票金额或支撑单据金额缺失，无法核对"
	}
	return fmt.Sprintf("发票 %s 元，订单/付款合计 %s 元，对不上",
		yuan(*g.InvoiceTotalCent), yuan(*g.SupportTotalCent))
}

// mergeVerdict 把"服务算出来的核对结果"合并进待写字段（纯函数，便于单测）。
//
// 规则（2026-10-16 加）：
//   - 表里的核对结果与本次计算不一致 → **照本次写**（它是机器结论，
//     人表态的列是「人工审核」/「审核备注」，已由 humanFields 保护）。
//     不写的后果：代建单当时算「缺件」、本人补齐材料后重抽，表里永远还是「缺件」
//     （而且那一行会永远挂在"需人工"里，实测踩到）。
//   - 判定**变了**才连差异说明一起改：否则会出现"存疑 + 说明写着缺件"的自相矛盾；
//     判定没变时两列都不动，免得抹掉人在差异说明里留的字（以及 notify 的「已通知」标记）。
func mergeVerdict(fields map[string]any, oldVerdict, newVerdict, newExplain, verdictHdr, explainHdr string) {
	newVerdict = strings.TrimSpace(newVerdict)
	// 没算出判定（不该发生）或表里已经是这个判定 → 什么都不写：
	// 保住"没有变化就跳过更新"（否则每同步一次都要 PATCH 一遍全表）。
	if newVerdict == "" || strings.EqualFold(strings.TrimSpace(oldVerdict), newVerdict) {
		return
	}
	fields[verdictHdr] = newVerdict
	if s := strings.TrimSpace(newExplain); s != "" {
		fields[explainHdr] = s
	}
}

// explainRow 生成给人看的差异说明；技术细节（哈希/模型/置信度）不进表。
func explainRow(r plannedRow) string {
	var parts []string
	if r.Group != nil {
		if r.Group.InvoiceTotalCent != nil {
			parts = append(parts, "发票 "+yuan(*r.Group.InvoiceTotalCent)+" 元")
		}
		if n := len(r.OrderEvs); n > 0 {
			parts = append(parts, fmt.Sprintf("订单 %d 张", n))
		} else if r.Group.SupportTotalCent != nil && len(r.PaymentEvs) == 0 {
			parts = append(parts, "无订单截图")
		}
		if n := len(r.PaymentEvs); n > 0 {
			parts = append(parts, fmt.Sprintf("付款 %d 张", n))
		}
	}
	s := strings.Join(parts, " / ")

	if r.Group != nil {
		for _, reason := range r.Group.Reasons {
			s = appendSentence(s, reason)
		}
	}
	// 大写校验是抓"数字读错"的主手段，但它属于技术细节 —— 只转成人话提示。
	for _, e := range append(append([]store.Evidence{}, r.InvoiceEvs...), r.OrderEvs...) {
		if e.UpperCheck == "UPPER_MISMATCH" {
			s = appendSentence(s, "发票小写与大写金额对不上（可能读错）")
			break
		}
	}
	for _, e := range r.InvoiceEvs {
		if e.TaxCheck != "" && e.TaxCheck != "OK" {
			s = appendSentence(s, "发票税额自检异常（可能读错）")
			break
		}
	}
	if r.Problem != "" {
		s = appendSentence(s, r.Problem)
	}
	if s == "" {
		s = "无差异"
	}
	return s
}

// ────────────────────────── 字段组装 ──────────────────────────

// buildRowFields 把一行组装成「报销核对」表的字段。
func buildRowFields(ctx context.Context, cfg *config.Config, c *feishu.Client, appToken string, r plannedRow, dryRun bool) (map[string]any, error) {
	// 人工审核初值由校验结果决定（docs/archive/30-review/33 §4，2026-10-12 收窄）：
	//   全部一致     → 「通过」（服务随后会自动同意审批）
	//   对不上(存疑) → 「驳回」（这是真的有问题，等人处理）
	//   其余(缺件/重复) → 「待审」—— 一张票都还没交、或这单被判重复，都不该显示成
	//                    "被驳回"（用户实测：缺件的代建空单显示"驳回"，看着像自动拒绝）
	// 注意：更新已有行时调用方会删掉该字段，绝不覆盖人已做出的判断。
	failWord := "驳回"
	passWord := "通过"
	pendingWord := "待审"
	if cfg != nil {
		if v := cfg.Dict.Rules.ReviewFail; v != "" {
			failWord = v
		}
		if v := cfg.Dict.Rules.ReviewPass; v != "" {
			passWord = v
		}
		if v := cfg.Dict.Rules.ReviewPending; v != "" {
			pendingWord = v
		}
	}
	initialReview := pendingWord
	switch {
	case r.Verdict == "一致" && r.Problem == "":
		initialReview = passWord
	case r.Verdict == "存疑":
		initialReview = failWord
	}

	f := map[string]any{
		cfg.Field(config.BaseReview, "instance_no"):  r.Sub.InstanceCode,
		cfg.Field(config.BaseReview, "human_review"): initialReview,
		cfg.Field(config.BaseReview, "archived"):     false,
	}
	setStr := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			f[k] = strings.TrimSpace(v)
		}
	}
	R := func(k string) string { return cfg.Field(config.BaseReview, k) }

	// ── 审批与表单字段 ──
	// ★ 超链接字段(type 15)必须写 {"link","text"} 对象，不能写纯字符串
	//   —— 否则报 1254068 URLFieldConvFail（实测踩过）。
	if r.Sub.Applink != "" {
		f[R("applink")] = map[string]string{"link": r.Sub.Applink, "text": "查看审批单"}
	}
	setStr(R("apply_status"), statusWord(r.Sub.Status))
	if r.Sub.StartTimeMS != nil {
		f[R("start_time")] = *r.Sub.StartTimeMS
	}
	// ★ 「发起人」线上是**人员字段**（2026-10-05 实测 type=11）。
	//   人员字段必须写 ID 数组：写姓名字符串会被飞书拒（1254066 UserFieldConvFail），
	//   而且是**整条记录**被拒 —— 新行根本落不了表。拿不到 ID 就干脆不写这一列
	//   （空着是诚实的，写坏了是把整行弄丢）。
	if oid := strings.TrimSpace(r.Sub.ApplicantOID); oid != "" {
		f[R("applicant")] = []map[string]any{{"id": oid}}
	} else if r.Sub.Applicant != "" {
		fmt.Printf("  ⚠ 实例 %s 没有提交人 open_id，跳过「发起人」列（姓名=%q）\n",
			short(r.Sub.InstanceCode), r.Sub.Applicant)
	}
	setStr(R("applicant_dept"), r.Sub.ApplicantDept)
	if len(r.Sub.Departments) > 0 {
		f[R("departments")] = r.Sub.Departments
	}
	setStr(R("material_type"), r.Sub.MaterialType)
	setStr(R("buyer"), r.Sub.Buyer)
	setStr(R("fund_source"), r.Sub.FundSource)
	setStr(R("is_alipay"), r.Sub.IsAlipay)

	// ── 本行（一张发票）──
	//
	// 只写"对人有用"的：发票号码是幂等键 + 核对时的第一对照项，必须留。
	// 配对键（订单号/支付宝交易号）、分组序号、号码来源都是中间产物 ——
	// 它们要表达的意思已经合并进「差异说明」的一句话里，不再单列。
	setStr(R("invoice_no"), r.InvoiceNo)
	// 关联采购审批号：这张发票单对应哪笔采购审批（2026-10-05 用户要求的新列）。
	//
	// ★ 2026-10-16：这一列线上是 **URL 字段（type 15）**，写纯字符串会被飞书拒 ——
	//   `1254068 URLFieldConvFail`，而且**整条记录**一起失败（新建行会直接落不了表）。
	//   必须写 {"link","text"} 对象，和「申请编号」那一列同一个写法。
	if serial := strings.TrimSpace(r.Sub.PurchaseApprovalNo); serial != "" {
		// link 用 `http://<编号>`：与线上已有的历史值同形（编号本身就是这一列的全部信息）。
		f[R("purchase_approval_no")] = applyLinkValue("http://"+serial, serial)
	}

	// ── 图读结果（以本行发票为准）──
	inv := firstEvidence(r.InvoiceEvs)
	if inv == nil {
		inv = firstOfKind(r.AllEvs, "invoice")
	}
	if inv != nil {
		if inv.AmountInclTaxCent != nil {
			f[R("amount")] = centsToYuan(*inv.AmountInclTaxCent)
		}
		if inv.TaxCent != nil {
			f[R("tax")] = centsToYuan(*inv.TaxCent)
		}
		if inv.Date != "" {
			if t, err := time.ParseInLocation("2006-01-02", inv.Date, time.Local); err == nil {
				f[R("invoice_date")] = t.UnixMilli()
			}
		}
		setStr(R("seller"), inv.Counterparty)
	}

	// ── 图片 → 附件字段（上传换 file_token）──
	if err := attach(ctx, c, appToken, f, R("invoice_att"), r.InvoiceEvs, dryRun); err != nil {
		return nil, err
	}
	if err := attach(ctx, c, appToken, f, R("order_att"), r.OrderEvs, dryRun); err != nil {
		return nil, err
	}
	if err := attach(ctx, c, appToken, f, R("payment_att"), r.PaymentEvs, dryRun); err != nil {
		return nil, err
	}
	// 兜底行：把整实例的图都挂上（否则人工看不到任何图）。
	if r.Group == nil {
		if err := attach(ctx, c, appToken, f, R("invoice_att"), inKind(r.AllEvs, "invoice"), dryRun); err != nil {
			return nil, err
		}
		if err := attach(ctx, c, appToken, f, R("order_att"), inKind(r.AllEvs, "order"), dryRun); err != nil {
			return nil, err
		}
		if err := attach(ctx, c, appToken, f, R("payment_att"), inKind(r.AllEvs, "payment"), dryRun); err != nil {
			return nil, err
		}
	}

	// ── 单行实例（= 整单一张发票）：附件以**表单**为准补齐 ──
	//
	// ★ 用户 2026-10-13 口径：「多个明细都在一张发票上时，表格里只记录一行，
	//   多张付款记录与多张订单截图**各放进一个格子中**」。
	//
	// 本地证据表是"抽取结果"，可能整单都没有（被判重复、抽取没入库），
	// 那种时候表里这一格会空着 —— 但审批表单里明明传了。单行时把表单里
	// 该控件的附件全部转存进这一格（多张 → 同一个附件格里多张图）。
	//   · 只在**这一格还是空的**时候补：本地已有证据时不覆盖，避免同一张图重复两次；
	//   · 只对**单行**这么做：多行时表单里的图分不清属于哪张票，全塞进去就是张冠李戴。
	if r.OnlyRow {
		fillFromForm := func(slot, keyword string) {
			if f[slot] != nil {
				return
			}
			urls := formAttachmentURLs(ctx, c, r.Sub.InstanceCode, keyword)
			if len(urls) == 0 {
				return
			}
			if err := attachURLs(ctx, c, appToken, f, slot, keyword, urls, dryRun); err != nil {
				fmt.Printf("  ⚠ %s 的「%s」从表单转存失败: %v\n", short(r.Sub.InstanceCode), keyword, err)
			}
		}
		fillFromForm(R("order_att"), "订单截图")
		fillFromForm(R("payment_att"), "付款记录")
		// ★ 2026-11-26：重复单/被去重拦下的票**不进 evidence**（sha 已存在），
		//   于是「发票」格一直空着——人看不到"重复的是哪张票"，归档也缺图。
		//   单行实例同样从表单转存一次（只在这一格是空的时候补，不会重复挂）。
		fillFromForm(R("invoice_att"), "发票")
	}

	// ── 核对结论 ──
	f[R("verdict")] = r.Verdict
	setStr(R("explain"), r.Explain)
	return f, nil
}

// formAttachmentURLs 读「27发票收集」表单里某个附件控件（按控件名包含匹配）的临时直链。
//
// 直链 24h 失效，所以拿到就立刻转存成多维表格附件（见 attachURLs）。
func formAttachmentURLs(ctx context.Context, c *feishu.Client, instanceCode, nameContains string) []string {
	if c == nil || instanceCode == "" || nameContains == "" {
		return nil
	}
	det, _, err := c.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return nil
	}
	ws, err := feishu.ParseForm(det.Form)
	if err != nil {
		return nil
	}
	for _, w := range ws {
		if w.Type == "attachmentV2" && strings.Contains(w.Name, nameContains) {
			return w.AttachmentURLs()
		}
	}
	return nil
}

// attachURLs 把若干临时直链下载后上传成多维表格附件，写进某个附件字段。
//
// namePrefix 是上传文件名前缀（「订单截图」/「付款记录」），几张就编号几张；
// 追加语义：同一个格子里已经有的附件不会被冲掉。
func attachURLs(ctx context.Context, c *feishu.Client, appToken string,
	f map[string]any, slot, namePrefix string, urls []string, dryRun bool) error {
	if namePrefix == "" {
		namePrefix = "附件"
	}
	var toks []map[string]string
	for i, u := range urls {
		if dryRun {
			toks = append(toks, map[string]string{"file_token": "(dry-run)"})
			continue
		}
		var buf bytes.Buffer
		res, err := c.DownloadTmpURL(ctx, u, &buf)
		if err != nil {
			return fmt.Errorf("下载第 %d 张失败: %w", i+1, err)
		}
		name := fmt.Sprintf("%s-%d%s", namePrefix, i+1, extByContentType(res.ContentType))
		tok, err := c.UploadMedia(ctx, appToken, "bitable_image", name, buf.Bytes())
		if err != nil {
			return fmt.Errorf("上传第 %d 张失败: %w", i+1, err)
		}
		toks = append(toks, map[string]string{"file_token": tok})
	}
	if len(toks) == 0 {
		return nil
	}
	if prev, ok := f[slot].([]map[string]string); ok {
		f[slot] = append(prev, toks...)
		return nil
	}
	f[slot] = toks
	return nil
}

// attach 把若干证据的本地图上传进某个附件字段。
//
// 同一槽位多张图（一发票多订单）→ 追加到同一个附件单元格。
func attach(ctx context.Context, c *feishu.Client, appToken string,
	f map[string]any, slot string, evs []store.Evidence, dryRun bool) error {

	var toks []map[string]string
	for _, e := range evs {
		pngs := e.LocalPNGs
		if len(pngs) == 0 && e.LocalPNG != "" {
			pngs = []string{e.LocalPNG}
		}
		if len(pngs) == 0 {
			continue
		}
		for _, p := range pngs {
			// ★ 上传名要跟**实际内容**一致：PDF 已被转成 PNG，
			//   若仍用原 PDF 文件名，人会点开一个叫 .pdf 的图片，产生困惑。
			upName := uploadName(e.Filename, p)
			if dryRun {
				toks = append(toks, map[string]string{"file_token": "(dry-run)"})
				continue
			}
			b, err := readLocal(p)
			if err != nil {
				return fmt.Errorf("读 %s 失败: %w", p, err)
			}
			tok, err := c.UploadMedia(ctx, appToken, "bitable_image", upName, b)
			if err != nil {
				return fmt.Errorf("上传 %s 失败: %w", upName, err)
			}
			toks = append(toks, map[string]string{"file_token": tok})
		}
	}
	if len(toks) == 0 {
		return nil
	}
	if prev, ok := f[slot].([]map[string]string); ok {
		f[slot] = append(prev, toks...)
		return nil
	}
	f[slot] = toks
	return nil
}

// ────────────────────────── 证据索引 ──────────────────────────

// evIndex 是某实例证据的两套索引：按 "槽位:序号" 精确查，按槽位名模糊查。
type evIndex struct {
	byRef  map[string]store.Evidence
	bySlot map[string][]store.Evidence
	all    []store.Evidence
}

func indexEvidence(evs []store.Evidence) evIndex {
	ix := evIndex{byRef: map[string]store.Evidence{}, bySlot: map[string][]store.Evidence{}, all: evs}
	for _, e := range evs {
		ix.byRef[store.EvRef(e.Slot, e.IndexNo)] = e
		ix.bySlot[e.Slot] = append(ix.bySlot[e.Slot], e)
	}
	return ix
}

// resolveOne 解析单个"槽位:序号"引用。
//
// 向后兼容：0005 之前的分组只存槽位名（不含 ":"），那种旧值退化成
// "该槽位的全部图" —— 旧数据本来也分不清是哪一张。
func resolveOne(ix evIndex, ref, slot string) []store.Evidence {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	if strings.Contains(ref, ":") {
		if e, ok := ix.byRef[ref]; ok {
			return []store.Evidence{e}
		}
		return nil
	}
	return ix.bySlot[ref]
}

// resolveMany 解析一串引用；refs 为空时退回槽位名列表，再退回空。
func resolveMany(ix evIndex, refs, slots []string) []store.Evidence {
	var out []store.Evidence
	for _, r := range refs {
		for _, e := range resolveOne(ix, r, "") {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		for _, s := range slots {
			out = append(out, ix.bySlot[s]...)
		}
	}
	return dedupEvidence(out)
}

func dedupEvidence(in []store.Evidence) []store.Evidence {
	seen := map[string]bool{}
	var out []store.Evidence
	for _, e := range in {
		k := store.EvRef(e.Slot, e.IndexNo)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, e)
	}
	return out
}

func inKind(evs []store.Evidence, kind string) []store.Evidence {
	var out []store.Evidence
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func hasKind(evs []store.Evidence, kind string) bool { return firstOfKind(evs, kind) != nil }

func firstOfKind(evs []store.Evidence, kind string) *store.Evidence {
	for i := range evs {
		if evs[i].Kind == kind {
			return &evs[i]
		}
	}
	return nil
}

func firstEvidence(evs []store.Evidence) *store.Evidence {
	if len(evs) == 0 {
		return nil
	}
	return &evs[0]
}

// ────────────────────────── 小工具 ──────────────────────────

// statusWord 把审批 API 的状态枚举映射成表里的中文选项。
//
// 不做映射会怎样：单选字段写入一个不存在的选项时，飞书会**自动新建选项**
// （或报错），表里就会出现中英混杂的状态。所以必须映射到现有选项。
var statusMap = map[string]string{
	"PENDING":   "审批中",
	"APPROVED":  "已通过",
	"REJECTED":  "已拒绝",
	"CANCELED":  "已取消",
	"WITHDRAWN": "已撤回",
	"DELETED":   "已删除",
}

func statusWord(s string) string {
	if w, ok := statusMap[strings.ToUpper(strings.TrimSpace(s))]; ok {
		return w
	}
	return s
}

func yuan(cent int64) string {
	neg := ""
	if cent < 0 {
		neg, cent = "-", -cent
	}
	return fmt.Sprintf("%s%d.%02d", neg, cent/100, cent%100)
}

func centsToYuan(c int64) float64 { return float64(c) / 100 }

func joinProblem(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "；" + b
}

// appendSentence 把一句补充说明接在已有文本后面，自动处理分隔符。
func appendSentence(s, extra string) string {
	extra = strings.TrimSpace(extra)
	if extra == "" {
		return s
	}
	if strings.TrimSpace(s) == "" {
		return extra
	}
	return s + "；" + extra
}

func shortTail(s string, n int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(无号)"
	}
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// readLocal 读取预处理后的图（库里存的是相对 data/extract 的路径）。
func readLocal(p string) ([]byte, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join("data/extract", p)
	}
	return os.ReadFile(p)
}

// uploadName 让上传文件名跟实际内容的后缀一致。
// 多页 PDF 转出多张 PNG 时，用 -第N页 区分，避免同名覆盖。
func uploadName(origName, localPath string) string {
	base := strings.TrimSuffix(origName, filepath.Ext(origName))
	if base == "" {
		base = filepath.Base(localPath)
		base = strings.TrimSuffix(base, filepath.Ext(base))
	}
	ext := strings.ToLower(filepath.Ext(localPath))
	if ext == "" {
		ext = ".png"
	}
	// 多页：invoice-1-1.png / invoice-1-2.png → 追加页码
	if m := regexp.MustCompile(`-(\d+)$`).FindStringSubmatch(strings.TrimSuffix(filepath.Base(localPath), ext)); len(m) == 2 {
		if page := m[1]; page != "1" {
			base = base + "-第" + page + "页"
		}
	}
	return base + ext
}

// ────────────────────────── 已有行 ──────────────────────────

// existingRow 是源表里已有的一行。
type existingRow struct {
	RecordID  string
	Code      string // 审批实例号
	InvoiceNo string // 发票号码（旧行可能为空）
	Review    string // 人工审核：待审/通过/驳回
	Verdict   string // 核对结果
	Note      string // 差异说明（可能带 notify 打的「已通知」标记）
	// Archived 是「已归档」复选框当前值。
	// ★ 2026-10-16：归档的**开关**改成读链头（本地库 status=已通过）之后，
	//   这个表里的标记只剩"别重复搬"的幂等用途（见 archive.go）。
	Archived bool

	// Fields 是该行的原始字段值（"只填空单元格"要用它判断哪些列已有值）。
	Fields map[string]json.RawMessage

	// Taken 只在 RunSync 内部用于"旧行已被本实例的第一行接管"的标记。
	Taken bool
}

// existingRows 返回源表里的全部行。
func existingRows(ctx context.Context, cfg *config.Config, c *feishu.Client, appToken, tableID string) ([]existingRow, error) {
	recs, err := c.SearchBitableRecords(ctx, appToken, tableID, nil, 500)
	if err != nil {
		return nil, err
	}
	var out []existingRow
	for _, r := range recs {
		code := textOfField(r.Fields[cfg.Field(config.BaseReview, "instance_no")])
		if code == "" {
			continue
		}
		out = append(out, existingRow{
			RecordID:  r.RecordID,
			Code:      code,
			InvoiceNo: textOfField(r.Fields[cfg.Field(config.BaseReview, "invoice_no")]),
			Review:    textOfField(r.Fields[cfg.Field(config.BaseReview, "human_review")]),
			Verdict:   textOfField(r.Fields[cfg.Field(config.BaseReview, "verdict")]),
			Note:      textOfField(r.Fields[cfg.Field(config.BaseReview, "explain")]),
			Archived:  boolCell(r.Fields[cfg.Field(config.BaseReview, "archived")]),
			Fields:    r.Fields,
		})
	}
	return out, nil
}

// PurgeInstance 删掉某审批实例在**「报销核对」+「报销整合」**里的全部行。
//
// 用途：审批被退回/撤回时，该单不该继续留在表里（需求原话：
// "被退回的就剔除掉"）。本地库用 store.DeleteInstance 清，表里用本函数清。
//
// ★ 2026-10-12 用户口径：整合表也要清。以前只清核对表，于是"归档过又被作废"的单
// 会永远躺在「报销整合」里（实测 EA990239 的归档副本就留着错的编号）。
func PurgeInstance(ctx context.Context, cfg *config.Config, instanceCode string) (int, error) {
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	total := 0
	var errs []string
	var purged []string // 被删掉的核对行 record_id（链头缓存要一起清）
	// 两张表都要清；旧配置里只有 feishu.bitable.tables.{submission,integrated} 的走兜底。
	for _, key := range []string{"review", "integrated"} {
		at, id := "", ""
		if b, ok := cfg.Base(config.BaseReview); ok {
			at, id = b.AppToken, cfg.Table(config.BaseReview, key)
		}
		if at == "" || id == "" {
			at = cfg.Feishu.Bitable.AppToken
			id = cfg.Feishu.Bitable.Tables[key]
		}
		if at == "" || id == "" {
			continue
		}
		rows, err := existingRows(ctx, cfg, client, at, id)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", key, err))
			continue
		}
		for _, r := range rows {
			if r.Code != instanceCode {
				continue
			}
			if err := client.DeleteBitableRecord(ctx, at, id, r.RecordID); err != nil {
				errs = append(errs, fmt.Sprintf("%s 删除 record=%s: %v", key, r.RecordID, err))
				continue
			}
			if key == "review" {
				purged = append(purged, r.RecordID)
			}
			total++
		}
	}
	// 链头缓存跟着删：否则这一行以后被重建时，旧链头会让首次对账误报"人工改动"。
	if len(purged) > 0 {
		if db, derr := store.Open(cfg.Paths.DB); derr == nil {
			if _, derr := db.DeleteReviewSnapshots(ctx, purged); derr != nil {
				errs = append(errs, fmt.Sprintf("清链头缓存: %v", derr))
			}
			_ = db.Close()
		}
	}
	// ★ 2026-11-09：这张发票任务被撤掉（退回/撤回/判重删除）→ 流水行上指向它的
	//   「🔗 关联发票任务」也要清，否则表里会留一个点不开的死链接。
	if total > 0 {
		if err := clearLedgerInvoiceTask(ctx, cfg, client, instanceCode); err != nil {
			errs = append(errs, fmt.Sprintf("清流水行「关联发票任务」: %v", err))
		}
	}
	if len(errs) > 0 {
		return total, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return total, nil
}

// ────────────────────────── 补正 ──────────────────────────

// SyncOptions 配置一次"落表"运行。
type SyncOptions struct {
	CfgPath string
	In      string // 已废弃：数据来源改为本地库，保留仅为兼容旧的命令行参数
	Limit   int
	DryRun  bool
	Update  bool
	// Only 非空时只处理这一个审批实例（常驻服务用：避免每次重传全部实例的附件）。
	Only string
	// Recheck: 不读本地库，直接按 review 策略修正源表里已有的行
	// （把「待审 且 核对一致」的自动改为「通过」）。
	// 用于**策略变更后补正历史数据**，不需要重新下载与识别。
	Recheck bool
}

// runRecheck 按 review 策略修正源表里已有的行：把「待审 且 核对一致」改为「通过」。
//
// 为什么需要：auto_pass_clean 是策略，策略可能后加。
// 加进来之前的行仍是「待审」，但它们其实没问题 —— 本函数补正这些历史行。
// **绝不改动人已表态的行**（通过/驳回保持原样）。
func runRecheck(cfgPath string, dryRun bool) error {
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
	if !cfg.Review.AutoPass() {
		fmt.Println("review.auto_pass_clean = false，无需补正")
		return nil
	}
	base, _ := cfg.Base(config.BaseReview)
	appToken := base.AppToken
	tableID := cfg.Table(config.BaseReview, "review")
	if appToken == "" || tableID == "" {
		appToken = cfg.Feishu.Bitable.AppToken
		tableID = cfg.Feishu.Bitable.Tables["submission"]
	}
	if appToken == "" || tableID == "" {
		return fmt.Errorf("配置缺少 bitable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	rows, err := existingRows(ctx, cfg, client, appToken, tableID)
	if err != nil {
		return err
	}
	fmt.Printf("扫描源表 %d 行，策略：核对一致 → 自动通过\n", len(rows))
	fixed := 0
	for _, row := range rows {
		if row.Review != "待审" || row.Verdict != "一致" {
			continue
		}
		if dryRun {
			fmt.Printf("  将自动通过 %s %s\n", short(row.Code), shortTail(row.InvoiceNo, 6))
			fixed++
			continue
		}
		if err := client.UpdateBitableRecord(ctx, appToken, tableID, row.RecordID,
			map[string]any{
				cfg.Field(config.BaseReview, "human_review"): cfg.Dict.Rules.ReviewPass,
				cfg.Field(config.BaseReview, "review_note"):  "自动通过（核对一致，无需人工）",
			}); err != nil {
			fmt.Printf("  ✗ %s 更新失败: %v\n", short(row.Code), err)
			continue
		}
		fixed++
		fmt.Printf("  ✓ %s %s 已自动通过\n", short(row.Code), shortTail(row.InvoiceNo, 6))
	}
	fmt.Printf("\n完成：补正 %d 行\n", fixed)
	return nil
}

// UnsuppressReviewRows 忘掉"这单的核对行被人删过"：清空本地记的 record_id，
// 下次 sync 就会（按本地库）重建那一行。
//
// 什么时候用：管理员删错了、或那单后来补齐材料要重新入表。
// 命令行：`serve -task unsuppress -instance <实例code>`（可加 -task-dry 先看）。
func UnsuppressReviewRows(cfgPath, instance string, dryRun bool) error {
	if instance == "" {
		return fmt.Errorf("unsuppress 需要 -instance <实例code>")
	}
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
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	insts, err := db.SyncInstanceOne(ctx, instance)
	if err != nil {
		return err
	}
	if len(insts) == 0 {
		return fmt.Errorf("本地库里没有实例 %s", short(instance))
	}
	old := insts[0].Sub.ReviewRecordIDs
	fmt.Printf("实例 %s 本地记的核对行: %v\n", short(instance), old)
	if dryRun {
		fmt.Println("（dry-run：不写库）")
		return nil
	}
	if err := db.SetReviewRecordIDs(ctx, instance, nil); err != nil {
		return err
	}
	fmt.Printf("✓ 已清空 → 下次 `-task sync` 会重建该实例的行\n")
	return nil
}
