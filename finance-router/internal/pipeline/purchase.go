// purchase 是"采购审批通过后"的两件事（docs/archive/30-review/33 §5）：
//
//	① 写流水：把该采购的每条【费用明细】写成「27 - 收支表」的一行【支出】；
//	② 代建发票单：创建一条提交人=采购提交人的「27发票收集」审批，预填能映射的字段，
//	   然后立刻把它退回到 START —— 这样发起人才能在飞书里补齐附件并重新提交。
//
// 三条硬约束：
//   - 「27 - 流动资金采购审批」镜像表**只读**（我们只 GET + 按 SourceID 对账）；
//   - 写表**只填空单元格**（新行全空 → 全写；已存在 → 只补空）；
//   - 幂等键 = 采购实例 code（重复事件不重复写流水 / 不重复建单）。
package pipeline

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// PurchaseOptions 配置一次采购处理。
type PurchaseOptions struct {
	CfgPath  string
	Instance string // 采购审批实例 code
	DryRun   bool
	Force    bool // 忽略本地已完成标记，重跑
}

// purchaseInfo 是从采购审批实例里抽出来的、要用的字段。
type purchaseInfo struct {
	InstanceCode  string
	SerialNumber  string // 审批编号（人看到的"单号"，如 202609300002）
	ApprovalCode  string
	ApprovalName  string // 审批定义名（如「采购审批 - 27Test」）
	Status        string // APPROVED / …
	ApplicantID   string // 提交人 user_id
	ApplicantOID  string // 提交人 open_id（写"人员"字段用）
	ApplicantDept string // 发起人部门名（尽力而为，可能为空）
	ProjectGroup  string
	Category      string
	ProjectName   string
	// WorkingCapital 是登记单的「是否走流动资金」（是/否）；新表单用它替代了「金额来源」。
	WorkingCapital string
	// MultiOrder 是「是否有多张订单」（radioV2，值就是「是」/「否」）。
	//
	// ★ 2026-10-22 新增控件（required）。语义：**这张采购单最终会不会有多张订单**
	//   （= 会不会有多张订单截图/多次付款）。本系统"一条费用明细 = 一个订单"（一条明细
	//   一行流水、一张商品图片、一张登记单），所以它必须和费用明细条数一致：
	//   多条明细 ⇔ 是；只有一条 ⇔ 否。选了「否」却填了多条明细（或反之）→ 提交时打回，
	//   见 purchasecheck.go。
	//   老实例（2026-10-22 之前提交的）没有这个控件 → 空串，不参与判断。
	MultiOrder string
	// ★ 2026-10-13 新表单第三个关联控件「项目审批负责人」（contact 人员）。
	//   ProjectApproverID 是控件给的原样 ID（实测是 user_id），ApproverOpenID 是解析结果，
	//   写采购申请表的**人员**列只能用 open_id。
	ProjectApproverID   string
	ApproverOpenID      string
	ProjectApproverName string // 仅用于日志/人读，不写表
	// LedgerFundSource 是**流水登记单**里的「金额来源」（登记人选的），只用来预填发票单的
	// 「资金来源」。采购审批表单里没有"钱从哪来"这个控件，所以只能从流水侧取；
	// 一笔采购有多行流水时取第一条非空值（同一笔采购的钱来源应当一致）。
	LedgerFundSource string
	Items            []purchaseItem
	Images           []string // 「商品图片」的临时直链（24h 有效，用来转存成附件）
	StartTimeMS      int64
	FinishTimeMS     int64
}

type purchaseItem struct {
	Name   string
	Spec   string
	Amount float64
	Qty    float64
	// Images 是这条明细自己的「商品图片」临时直链。
	//
	// ★ 2026-10-14 用户口径：「商品图片和明细绑定，一个明细只能填一张」——
	//   审批表单里「商品图片（只能填一张）」已经**挪进费用明细**（每条明细一个附件控件），
	//   所以图片跟着明细走：第 N 条明细的图只写第 N 行。
	//   老实例（图片是整单一个顶层控件）没有这个字段，见 info.Images 的回退。
	Images []string
}

func RunPurchase(ctx context.Context, opts PurchaseOptions) error {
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
	appr, ok := cfg.ApprovalByRole(config.RolePurchase)
	if !ok || appr.Code == "" {
		return fmt.Errorf("配置里没有 role=purchase 的审批（feishu.approvals）")
	}
	if opts.Instance == "" {
		return fmt.Errorf("必须指定采购实例 code")
	}

	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()

	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	detail, _, err := client.GetInstanceDetail(ctx, opts.Instance)
	if err != nil {
		return fmt.Errorf("读采购实例 %s: %w", opts.Instance, err)
	}
	// ★ 2026-10-26：被**级联作废**过的采购立了墓碑（draft_state=voided）→ 绝不再重建行。
	//   否则补漏扫描把"已通过但本地没处理过"的采购重新跑一遍，刚删掉的行又长回来。
	if !opts.Force {
		if prev, ok, _ := db.GetPurchase(ctx, opts.Instance); ok && prev.DraftState == "voided" {
			fmt.Printf("  ⊘ 采购 %s 已被级联作废 → 跳过（要重建请用 -force）\n", short(opts.Instance))
			return nil
		}
	}
	if !opts.Force {
		if prev, ok, err := db.GetPurchase(ctx, opts.Instance); err == nil && ok &&
			prev.InvoiceInstanceCode != "" && prev.DraftState == "awaiting_applicant" {
			fmt.Printf("  = 采购 %s 已处理过（发票单 %s，%s），跳过\n",
				short(opts.Instance), short(prev.InvoiceInstanceCode), prev.DraftState)
			return nil
		}
	}

	info, err := parsePurchase(detail)
	if err != nil {
		return err
	}
	// ★ 2026-11-30 新口径：采购通过 → 直接为每个明细开发票单；流水登记只有一张（合计金额）。
	//   判据按 purchase_sync.created_at（与 per_item_since 同法）：在途旧采购继续走旧口径。
	direct := usePerPurchaseRegister(ctx, cfg, db, info.InstanceCode)
	if direct {
		fmt.Printf("  口径 = 直接开票（每条明细一张）+ 一采购一张流水登记（金额=明细合计）\n")
	}
	// 新口径（一明细一发票单）：每个明细都已经有待提交的发票单 → 整单已处理过，跳过。
	// 例外：上次处理失败（failed/blocked）要重跑，不能被"发票单都建好了"挡住（登记单可能还没建）。
	if !opts.Force && usePerItemInvoice(ctx, cfg, db, info.InstanceCode) &&
		itemInvoicesAllAwaiting(ctx, db, info.InstanceCode, len(info.Items)) &&
		!purchaseNeedsRetry(ctx, db, info.InstanceCode) {
		fmt.Printf("  = 采购 %s 的每个明细都已有待提交的发票单，跳过\n", short(info.InstanceCode))
		return nil
	}
	status := strings.ToUpper(strings.TrimSpace(detail.Status))
	if status != "APPROVED" {
		return fmt.Errorf("采购实例 %s 状态是 %s（只处理 APPROVED）", short(opts.Instance), detail.Status)
	}
	// 「项目审批负责人」（contact 控件）要换成 open_id 才能写进人员列。
	resolveApproverOpenID(ctx, client, info)
	// ★ 2026-10-14 口径：一条明细只能填一张商品图片，多了**提交时就该被退回**
	//   （见 BouncePurchaseFormChecks）。真走到"已通过"这里说明那一步没拦住
	//   （例如审批节点是自动通过、没有 PENDING 事件）—— 不能丢图，但必须大声说。
	if over := CheckItemImageOverflow(info); len(over) > 0 {
		var parts []string
		for _, o := range over {
			parts = append(parts, fmt.Sprintf("%s=%d 张", o.Name, o.Count))
		}
		fmt.Printf("  ⚠ 采购 %s 有 %d 条明细的商品图片多于 1 张（本该在提交时被退回）：%s\n"+
			"     ↳ 仍按明细原样落表，请人工确认这几行的「商品图片」\n",
			short(info.InstanceCode), len(over), strings.Join(parts, "、"))
	}
	// ★ 2026-10-22 同理：「是否有多张订单」与明细条数不符，本该在提交时被打回。
	//   到了"已通过"就只能告警（不能撤回审批），下游仍按明细原样落表。
	if reason := CheckMultiOrderMismatch(info); reason != "" {
		fmt.Printf("  ⚠ 采购 %s 的表单自相矛盾（本该在提交时被退回）：%s\n"+
			"     ↳ 仍按明细原样落表，请人工确认这笔采购到底有几张订单\n",
			short(info.InstanceCode), reason)
	}
	approverLog := info.ProjectApproverName
	if approverLog == "" {
		approverLog = info.ProjectApproverID
	}
	if approverLog == "" {
		approverLog = "（未填）"
	}
	fmt.Printf("▶ 采购 %s 通过：所属项目组=%s 明细=%d 条 提交人=%s 项目审批负责人=%s\n",
		short(info.InstanceCode), info.ProjectGroup, len(info.Items), info.ApplicantID, approverLog)

	// 部门对照：config 字典 + 本地学到的 + 通讯录（有 contact:department.base:readonly 时）。
	// 顺手把通讯录结果 learn 进本地，下次不依赖网络。
	deptByName, deptByID := loadDepts(ctx, client, db, cfg)
	if info.ApplicantDept == "" && detail.DepartmentID != "" {
		info.ApplicantDept = deptByID[detail.DepartmentID]
		if info.ApplicantDept == "" {
			if n, err := client.GetDepartmentName(ctx, detail.DepartmentID); err == nil {
				info.ApplicantDept = n
			}
		}
	}

	flowApp := cfg.Table(config.BaseFlow, "ledger")
	purchaseTbl := cfg.Table(config.BaseFlow, "purchase")
	flowBase, _ := cfg.Base(config.BaseFlow)
	if flowApp == "" || flowBase.AppToken == "" {
		return fmt.Errorf("配置缺少 flow base（feishu.bitable.bases.flow）")
	}

	// ── ① 镜像行（只读对账）──
	mirrorID, finishMS := "", info.FinishTimeMS
	if purchaseTbl != "" {
		if rec, err := findMirrorRecord(ctx, cfg, client, flowBase.AppToken, purchaseTbl, info.InstanceCode); err != nil {
			fmt.Printf("  ⚠ 读采购镜像表失败（继续，仅少了回链）: %v\n", err)
		} else if rec != nil {
			mirrorID = rec.RecordID
			if finishMS == 0 {
				if v := intOfField(rec.Fields[cfg.Field("purchase", "finish_time")]); v > 0 {
					finishMS = v
				}
			}
			fmt.Printf("  ✓ 匹配到镜像行 %s\n", mirrorID)
		} else {
			fmt.Printf("  ⚠ 镜像表里还没同步到该采购（连接器有延迟），本次不回链\n")
		}
	}

	// ── ② 写流水：每条费用明细一行 ──
	// ★ 幂等：本地已经记过流水行就不再写第二遍。
	//   （否则"流水写完、代建发票单失败"重跑时会重复记账。）
	applink := buildApprovalApplink(cfg, info.InstanceCode)
	ledgerIDs := []string{}
	if prev, ok, _ := db.GetPurchase(ctx, info.InstanceCode); ok && len(prev.LedgerRecordIDs) > 0 && !opts.Force {
		ledgerIDs = append(ledgerIDs, prev.LedgerRecordIDs...)
		if prev.MirrorRecordID != "" && mirrorID == "" {
			mirrorID = prev.MirrorRecordID
		}
		fmt.Printf("  = 流水已写过 %d 行，跳过重复写入\n", len(ledgerIDs))
	} else {
		for i, it := range info.Items {
			fields := buildLedgerFields(cfg, info, it, applink, mirrorID, finishMS)
			if direct {
				// 直接开票口径：先把两项确定信息填上（登记单通过后按登记数据覆盖）。
				applyDirectLedgerDefaults(cfg, fields)
			}
			if opts.DryRun {
				b, _ := json.Marshal(fields)
				fmt.Printf("  [dry-run] 流水行 %d: %s\n", i+1, trunc(string(b), 300))
				continue
			}
			recID, err := client.CreateBitableRecord(ctx, flowBase.AppToken, flowApp, fields)
			if err != nil {
				return fmt.Errorf("写流水第 %d 行失败: %w%s", i+1, err,
					writeDeniedHint(ctx, client, cfg, flowBase.AppToken, err))
			}
			ledgerIDs = append(ledgerIDs, recID)
			fmt.Printf("  ✓ 流水行 %d record=%s 金额=%.2f（表单金额=总价，数量 %s）科目=%s\n",
				i+1, recID, ledgerAmount(it),
				strconv.FormatFloat(it.Qty, 'f', -1, 64), cfg.SubjectForGroup(info.ProjectGroup))
		}
	}

	// ── ③ 写「27采购申请表」（wiki；字段对齐参考表 tbllUFPS…）──
	// 一条费用明细一行（参考表的明细列是单数，SourceID 也带 -N 序号）。
	requestIDs := []string{}
	if prBase, ok := cfg.Base(config.BasePurchaseRequest); ok {
		prTable := cfg.Table(config.BasePurchaseRequest, "request")
		if prTable == "" {
			fmt.Printf("  ⚠ 配了 purchase_request base 但没配 tables.request，跳过写采购申请表\n")
		} else {
			prevReq := []string{}
			if prev, ok, _ := db.GetPurchase(ctx, info.InstanceCode); ok {
				prevReq = prev.RequestRecordIDs
			}
			switch {
			case len(prevReq) > 0 && !opts.Force:
				requestIDs = append(requestIDs, prevReq...)
				fmt.Printf("  = 采购申请表已写过 %d 行，跳过\n", len(requestIDs))
			default:
				for i, it := range info.Items {
					fields := buildRequestFields(cfg, info, it, applink)
					if opts.DryRun {
						b, _ := json.Marshal(fields)
						fmt.Printf("  [dry-run] 采购申请表行 %d: %s\n", i+1, trunc(string(b), 300))
						continue
					}
					recID, err := client.CreateBitableRecord(ctx, prBase.AppToken, prTable, fields)
					if err != nil {
						// ★ 流水已经写了：必须把已完成的产物落本地，否则重跑会重复记账。
						_ = db.UpsertPurchase(ctx, store.PurchaseSync{
							PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
							ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
							ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
							LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
							DraftState: "failed", LastError: err.Error(),
						})
						return fmt.Errorf("写「27采购申请表」第 %d 行失败（流水已写 %d 行，已落本地）：%w%s",
							i+1, len(ledgerIDs), err,
							writeDeniedHint(ctx, client, cfg, prBase.AppToken, err))
					}
					requestIDs = append(requestIDs, recID)
					fmt.Printf("  ✓ 采购申请表行 %d record=%s %s\n", i+1, recID, it.Name)
					// ★ 2026-10-14 用户口径：商品图片与明细绑定（一条明细一张图）→
					//   第 N 条明细的图写第 N 行；老实例（整单一个控件）见 rowImages 的回退。
					if imgs := rowImages(info, it, i); len(imgs) > 0 {
						n, err := attachRequestImages(ctx, client, cfg, prBase.AppToken, prTable,
							recID, imgs)
						if err != nil {
							fmt.Printf("  ⚠ 商品图片转存失败（不影响其它字段）: %v\n", err)
						} else {
							fmt.Printf("  ✓ 商品图片已转存 %d 张为附件\n", n)
						}
					}
				}
			}
		}
	}

	// ── ③.5 私信提交人：这个项目组的可用余额（2026-10-13 用户要求）──
	//
	// 放在"流水/采购申请表都写完"之后、"交给登记人"之前：
	//   - 采购通过这件事已经落地（消息里报的余额才有意义）；
	//   - 后面的登记/开票环节就算失败，余额消息也已经发出去了（本来就不该被它们牵连）。
	// 失败只告警：余额是附赠信息，任何读取问题都不该影响采购链路（见 balance.go）。
	if !opts.DryRun {
		if err := NotifyPurchaseBalance(ctx, cfg, client, db, info); err != nil {
			fmt.Printf("  ⚠ 项目组余额私信失败（不影响采购链路）: %v\n", err)
		}
	}

	// ── ④ 把流水交给登记人（两种模式），全部都登记完了才开票 ──
	//
	// 用户 2026-09-21/22 定的新流程：采购通过后**先不**给提交人开发票单，
	// 先让流水登记人核对/补齐（登记数据为准），全部明细都登记完成后
	// 由 maybeCreateInvoiceForPurchase() 再给提交人开票。
	//
	// flow_register.mode：
	//   notify（默认）= **不代建审批**，只私信登记人待登记内容，由他自己发「27-流水登记」；
	//   draft          = 代建预填好的登记单并退回到发起（要求该审批有真实审批人）；
	//   未配登记人 / disabled → 退回旧行为：直接开票（配置没到位也不会卡死链路）。
	registerCodes := make([]string, len(info.Items))
	if prev, ok, _ := db.GetPurchase(ctx, info.InstanceCode); ok {
		copy(registerCodes, prev.FlowRegisterCodes)
	}
	invoiceCode := ""
	registerNotifyErr := ""
	registerAppr, hasRegister := cfg.ApprovalByRole(config.RoleLedgerRegister)
	mode, modeWhy := ResolveRegisterMode(ctx, cfg, client)
	useRegister := hasRegister && registerAppr.Code != "" && cfg.RegisterUserID() != "" &&
		!cfg.FlowRegister.Disabled && mode != "off"
	if useRegister && !opts.DryRun {
		fmt.Printf("  流水登记模式 = %s（%s）\n", mode, modeWhy)
	}
	switch {
	case direct:
		// ── 2026-11-30 新口径 ──
		// ① 发票单：采购通过就为每个明细各建一张（用户要求"直接创建"，不等流水登记）。
		//    付款记录不填（该控件已从发票审批单删除）。
		if opts.DryRun {
			fmt.Printf("  [dry-run] 将为 %d 条明细各代建发票单（直接开票，不等流水登记）\n", len(info.Items))
		} else if inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect); !ok || inv.Code == "" {
			fmt.Printf("  ⚠ 配置里没有 role=invoice_collect 的审批 → 跳过开票\n")
		} else if err := createItemInvoicesNoRegister(ctx, cfg, client, db, deptByName, info,
			ledgerIDs, "是", invoiceBuildOpts{}); err != nil {
			_ = db.UpsertPurchase(ctx, store.PurchaseSync{
				PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
				ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
				ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
				LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
				DraftState: "failed", LastError: err.Error(),
			})
			return fmt.Errorf("代建明细发票单失败（流水已写 %d 行）：%w", len(ledgerIDs), err)
		}

		// ② 这一笔采购只建**一张**流水登记单：金额 = 所有明细之和。
		//    重跑时先从本地 flow_register 找回上次建的那张（保证不会重复建单）。
		regCode := ""
		if regs, rerr := db.FlowRegistersOfPurchase(ctx, info.InstanceCode); rerr == nil {
			for _, r := range regs {
				if r.ItemIndex <= 0 && r.InstanceCode != "" {
					regCode = r.InstanceCode
					break
				}
			}
		}
		total := purchaseRegisterTotal(info)
		switch {
		case regCode != "":
			fmt.Printf("  = 整采购流水登记单已代建过（%s，合计 %.2f），跳过\n", short(regCode), total)
		case opts.DryRun:
			form, _ := buildPurchaseRegisterForm(cfg, info, total, info.FinishTimeMS)
			b, _ := json.Marshal(form)
			fmt.Printf("  [dry-run] 流水登记单（整采购 1 张，登记人=%s，合计 %.2f）: %s\n",
				cfg.RegisterUserID(), total, trunc(string(b), 320))
		case registerAppr.Code == "" || cfg.RegisterUserID() == "":
			fmt.Printf("  ⚠ 没配流水登记审批/登记人 → 跳过流水登记（发票单已发）\n")
		default:
			code, derr := createPurchaseRegisterDraft(ctx, cfg, client, registerAppr.Code,
				info, total, info.FinishTimeMS, info.InstanceCode+"-ALL")
			if code == "" {
				_ = db.UpsertPurchase(ctx, store.PurchaseSync{
					PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
					ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
					ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
					LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
					DraftState: "failed", LastError: derr.Error(),
				})
				return fmt.Errorf("代建流水登记单失败（发票单已发、流水已写 %d 行）：%w",
					len(ledgerIDs), derr)
			}
			regCode = code
			state, lastErr := store.FlowRegisterAwaiting, ""
			if derr != nil {
				state, lastErr = store.FlowRegisterBlocked, derr.Error()
			}
			if uerr := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
				InstanceCode:         code,
				PurchaseInstanceCode: info.InstanceCode,
				LedgerRecordID:       "",
				ItemIndex:            0,
				State:                state,
				LastError:            lastErr,
			}); uerr != nil {
				fmt.Printf("  ⚠ 流水登记单本地留痕失败（不影响流程）: %v\n", uerr)
			}
			if derr != nil {
				fmt.Printf("  ⚠ 流水登记单 %s 建出来了，但退回失败: %v\n", short(code), derr)
				_ = db.UpsertPurchase(ctx, store.PurchaseSync{
					PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
					ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
					ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
					LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
					FlowRegisterCodes: []string{code},
					DraftState:        "blocked", LastError: derr.Error(),
				})
				return fmt.Errorf("流水登记单 %s 建出来了但退回失败（需人工退回）: %w", short(code), derr)
			}
			if nerr := notifyPurchaseRegistrant(ctx, cfg, client, info, code, total); nerr != nil {
				fmt.Printf("  ⚠ 通知登记人失败（不影响流水）: %v\n", nerr)
			}
			fmt.Printf("  ✓ 流水登记单 %s（整采购 1 张，合计 %.2f，已退回发起）\n", short(code), total)
		}

		// ③ 该采购**所有**流水行的「流水审批ID」都指向这张登记单（回写时按采购找全部行）。
		if regCode != "" && !opts.DryRun {
			if fid := cfg.Field("ledger", "flow_id"); fid != "" {
				for _, lid := range ledgerIDs {
					if uerr := client.UpdateBitableRecord(ctx, flowBase.AppToken, flowApp, lid,
						map[string]any{fid: map[string]string{
							"link": buildApprovalApplink(cfg, regCode), "text": "查看流水登记"}}); uerr != nil {
						fmt.Printf("  ⚠ 流水行 %s 的「流水审批ID」写入失败（不影响登记）: %v\n", lid, uerr)
					}
				}
			}
		}
		if regCode != "" {
			registerCodes = make([]string, len(info.Items))
			registerCodes[0] = regCode
		}
	case useRegister && mode == "notify":
		// 只发私信：登记人自己开单，提交即通过 → 事件回来时按备注/金额匹配流水行
		if opts.DryRun {
			fmt.Printf("  [dry-run] 将私信登记人 %s：为 %d 条明细做流水登记\n",
				cfg.RegisterUserID(), len(info.Items))
			break
		}
		if err := notifyPendingRegister(ctx, cfg, client, info, ledgerIDs); err != nil {
			fmt.Printf("  ⚠ 通知登记人失败（不影响流水）: %v\n", err)
			registerNotifyErr = err.Error()
		} else {
			fmt.Printf("  ✓ 已私信登记人 %s：请为 %d 条明细做流水登记\n",
				cfg.RegisterUserID(), len(info.Items))
		}
	case useRegister:
		created := 0
		var itemErrs, blockedErrs []string
		for i, it := range info.Items {
			uuid := fmt.Sprintf("%s-%d", info.InstanceCode, i+1)
			if registerCodes[i] != "" && !opts.Force {
				// 上一张还"活着"就跳过；上一张**退回失败**（例如审批节点是自动通过、
				// 单子已经废了）→ 换 uuid 重建一张，并把旧留痕丢掉，否则永远补不回来。
				// ★ blocked 状态不会被补漏扫描自动重试（否则每 10 分钟多建一张作废单），
				//   所以这里的重建只在"人工补跑"时会走到。
				if r, ok, _ := db.GetFlowRegister(ctx, registerCodes[i]); !ok ||
					(r.State != store.FlowRegisterFailed && r.State != store.FlowRegisterBlocked) {
					fmt.Printf("  = 明细 %d 的流水登记单已代建过（%s），跳过\n", i+1, short(registerCodes[i]))
					continue
				}
				fmt.Printf("  ⟳ 明细 %d 上次的登记单 %s 没退回去 → 重建一张\n",
					i+1, short(registerCodes[i]))
				_ = db.DeleteFlowRegister(ctx, registerCodes[i])
				registerCodes[i] = ""
				uuid = fmt.Sprintf("%s-%d-r%d", info.InstanceCode, i+1, time.Now().Unix())
			}
			if opts.DryRun {
				form, _ := buildFlowRegisterForm(cfg, info, it, info.FinishTimeMS)
				b, _ := json.Marshal(form)
				fmt.Printf("  [dry-run] 流水登记单 %d（登记人=%s）: %s\n",
					i+1, cfg.RegisterUserID(), trunc(string(b), 320))
				continue
			}
			// ★ 建单与退回分开看：只要**建出来了**（code 非空）就必须落本地 +
			//   写「流水审批ID」，否则重跑会再建一张（UUID 冲突 60012）或让
			//   覆盖时认不出这行（会把登记数据写成一张新行）。
			code, derr := createFlowRegisterDraft(ctx, cfg, client, registerAppr.Code,
				info, it, i+1, info.FinishTimeMS, uuid)
			if code == "" {
				itemErrs = append(itemErrs, fmt.Sprintf("明细 %d 建单失败: %v", i+1, derr))
				_ = db.UpsertPurchase(ctx, store.PurchaseSync{
					PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
					ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
					ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
					LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
					FlowRegisterCodes: registerCodes,
					DraftState:        "failed", LastError: derr.Error(),
				})
				continue
			}
			registerCodes[i] = code
			created++
			// 流水行的「流水审批ID」（主字段）指向登记单 —— 也是覆盖时的幂等锚点
			if i < len(ledgerIDs) {
				if fid := cfg.Field("ledger", "flow_id"); fid != "" {
					if err := client.UpdateBitableRecord(ctx, flowBase.AppToken, flowApp, ledgerIDs[i],
						map[string]any{fid: map[string]string{
							"link": buildApprovalApplink(cfg, code), "text": "查看流水登记"}}); err != nil {
						fmt.Printf("  ⚠ 流水行 %s 的「流水审批ID」写入失败（不影响登记）: %v\n", ledgerIDs[i], err)
					}
				}
			}
			state := store.FlowRegisterAwaiting
			lastErr := ""
			if derr != nil {
				// 建出来了但退不回去 = 审批定义侧的问题（blocked）：
				// 不要交给补漏扫描自动重试，否则每轮都新建一张作废单。
				state, lastErr = store.FlowRegisterBlocked, derr.Error()
				blockedErrs = append(blockedErrs, fmt.Sprintf("明细 %d: %v", i+1, derr))
			}
			if err := db.UpsertFlowRegister(ctx, store.FlowRegisterSync{
				InstanceCode:         code,
				PurchaseInstanceCode: info.InstanceCode,
				LedgerRecordID:       ledgerRecordIDAt(ledgerIDs, i),
				ItemIndex:            i + 1,
				State:                state,
				LastError:            lastErr,
			}); err != nil {
				fmt.Printf("  ⚠ 登记单本地留痕失败（不影响流程）: %v\n", err)
			}
			if derr != nil {
				fmt.Printf("  ⚠ 流水登记单 %d = %s 建出来了，但退回失败: %v\n", i+1, short(code), derr)
				continue
			}
			fmt.Printf("  ✓ 流水登记单 %d = %s（已退回发起，待 %s 提交）\n", i+1, short(code), cfg.RegisterUserID())
		}
		if created > 0 {
			var names []string
			for _, it := range info.Items {
				names = append(names, it.Name)
			}
			_ = notifyRegistrant(ctx, cfg, client, info, registerCodes, names)
		}
		if len(itemErrs) > 0 || len(blockedErrs) > 0 {
			all := append(append([]string{}, itemErrs...), blockedErrs...)
			// 状态口径：
			//   failed  = 有单没建出来（网络/表单/日期等）→ 补漏扫描会自动重试
			//   blocked = 单建出来了但没退回去（审批定义问题）→ 只人工补跑
			state := "blocked"
			if len(itemErrs) > 0 {
				state = "failed"
			}
			_ = db.UpsertPurchase(ctx, store.PurchaseSync{
				PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
				ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
				ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
				LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
				FlowRegisterCodes: registerCodes,
				DraftState:        state, LastError: strings.Join(all, "; "),
			})
			return fmt.Errorf("流水登记单有 %d 项没成功（%s）: %s", len(all), state, strings.Join(all, "; "))
		}
		// ★ 登记单都建好了：如果**登记已经全部完成**（例如本地发票单被撤回、
		//   关联被清掉之后有人重跑这张采购），这里顺手把发票单开出来。
		//   判据在 maybeCreateInvoiceForPurchase 里（全部登记 applied），
		//   刚建完登记单时它只会打印「还有 N/N 行流水没登记 → 暂不开票」，是幂等的。
		if err := maybeCreateInvoices(ctx, cfg, client, db, info.InstanceCode); err != nil {
			fmt.Printf("  ⚠ 检查「是否该开票」失败（不影响采购链路）: %v\n", err)
		}
	default:
		if inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect); ok && inv.Code != "" &&
			usePerItemInvoice(ctx, cfg, db, info.InstanceCode) {
			// 新口径：没有登记单，每个明细直接各开一张（无转账截图）。
			if opts.DryRun {
				fmt.Printf("  [dry-run] 将为 %d 条明细各代建发票单（提交人=%s）\n", len(info.Items), info.ApplicantID)
			} else if err := createItemInvoicesNoRegister(ctx, cfg, client, db, deptByName, info,
				ledgerIDs, "", invoiceBuildOpts{}); err != nil {
				return fmt.Errorf("代建明细发票单失败（流水已写 %d 行）: %w", len(ledgerIDs), err)
			}
		} else if inv, ok := cfg.ApprovalByRole(config.RoleInvoiceCollect); ok && inv.Code != "" {
			prevInv := ""
			if prev, ok, _ := db.GetPurchase(ctx, info.InstanceCode); ok {
				prevInv = prev.InvoiceInstanceCode
			}
			switch {
			case prevInv != "" && !opts.Force:
				invoiceCode = prevInv
				fmt.Printf("  = 发票单已代建过（%s），跳过\n", short(invoiceCode))
			case opts.DryRun:
				fmt.Printf("  [dry-run] 将代建发票单（提交人=%s，名称=%s，预填购买人/物资所属部门）\n",
					info.ApplicantID, invoiceName(cfg, info))
			default:
				invoiceCode, err = createInvoiceDraft(ctx, cfg, client, db, deptByName, inv.Code, info, nil)
				if err != nil {
					// 发票单失败不掩盖流水已写：记状态，返回错误让人看见
					_ = db.UpsertPurchase(ctx, store.PurchaseSync{
						PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
						ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
						ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
						LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
						InvoiceInstanceCode: invoiceCode,
						DraftState:          "failed", LastError: err.Error(),
					})
					return fmt.Errorf("代建发票单失败（流水已写 %d 行）: %w", len(ledgerIDs), err)
				}
				fmt.Printf("  ✓ 已代建发票单 %s 并退回发起人\n", short(invoiceCode))
				_ = notifyApplicant(ctx, cfg, client, info, invoiceCode, "")
			}
		}
	}

	// ── ④ 本地留痕（幂等锚点）──
	if !opts.DryRun {
		if err := db.UpsertPurchase(ctx, store.PurchaseSync{
			PurchaseInstanceCode: info.InstanceCode, ApprovalCode: info.ApprovalCode,
			ApplicantUserID: info.ApplicantID, PurchaseStatus: status,
			ProjectGroup: info.ProjectGroup, MirrorRecordID: mirrorID,
			LedgerRecordIDs: ledgerIDs, RequestRecordIDs: requestIDs,
			FlowRegisterCodes:   registerCodes,
			InvoiceInstanceCode: invoiceCode,
			DraftState:          draftStateFor(mode, invoiceCode, registerNotifyErr),
		}); err != nil {
			return fmt.Errorf("写本地采购记录失败: %w", err)
		}
	}
	regDesc := "—"
	switch {
	case useRegister && mode == "notify":
		regDesc = fmt.Sprintf("待登记 %d 笔", len(info.Items))
	case useRegister:
		n := 0
		for _, c := range registerCodes {
			if c != "" {
				n++
			}
		}
		regDesc = fmt.Sprintf("流水登记 %d 张", n)
	}
	fmt.Printf("✓ 采购 %s 处理完成（流水 %d 行，%s，发票单 %s）\n",
		short(info.InstanceCode), len(ledgerIDs), regDesc, short(invoiceCode))
	return nil
}

// draftStateFor 决定本地记录的 draft_state —— 它同时是补漏扫描的幂等锚点，
// 所以口径要说清：failed = 可以自动重试；其余 = 已处理过（别重复动作）。
// purchaseNeedsRetry 表示上一次处理**没收尾**（建单失败/退回失败），
// 即使发票单都建出来了也要允许重跑——否则流水登记单可能永远补不出来。
func purchaseNeedsRetry(ctx context.Context, db *store.DB, purchaseCode string) bool {
	prev, ok, err := db.GetPurchase(ctx, purchaseCode)
	if err != nil || !ok || prev == nil {
		return false
	}
	return prev.DraftState == "failed" || prev.DraftState == "blocked"
}

// applyDirectLedgerDefaults 在"直接开票"口径下先给流水行填两项确定的信息
// （用户 2026-11-30：一律走流动资金、金额去向=物资购买）：
//
//	是否走流动资金 = 是
//	金额去向       = 物资购买
//
// 流水登记单通过后会按登记数据覆盖（见 ledgerSharedFields）；登记单一直没填也不影响记账。
func applyDirectLedgerDefaults(cfg *config.Config, f map[string]any) {
	if v := cfg.Field("ledger", "working_capital"); v != "" {
		f[v] = "是"
	}
	if v := cfg.Field("ledger", "amount_dest"); v != "" {
		f[v] = "物资购买"
	}
}

func draftStateFor(mode, invoiceCode, notifyErr string) string {
	if mode == "notify" {
		if notifyErr != "" {
			return "failed" // 私信没发出去 → 让补漏扫描重试
		}
		return "awaiting_register"
	}
	return "awaiting_applicant"
}

// ledgerRecordIDAt 安全取第 i 个流水行 id（明细数与流水行数理论上一一对应，
// 但表被人手动删过行时可能短，这里不 panic）。
func ledgerRecordIDAt(ids []string, i int) string {
	if i >= 0 && i < len(ids) {
		return ids[i]
	}
	return ""
}

// parsePurchase 抽取采购审批里我们需要的字段。
func parsePurchase(detail *feishu.InstanceDetail) (*purchaseInfo, error) {
	ws, err := feishu.ParseForm(detail.Form)
	if err != nil {
		return nil, fmt.Errorf("解析采购 form: %w", err)
	}
	info := &purchaseInfo{
		InstanceCode: detail.InstanceCode,
		SerialNumber: strings.TrimSpace(detail.SerialNumber),
		ApprovalCode: detail.ApprovalCode,
		ApprovalName: detail.ApprovalName,
		Status:       detail.Status,
		ApplicantID:  detail.UserID,
		ApplicantOID: detail.OpenID,
	}
	if ms, err := strconv.ParseInt(strings.TrimSpace(detail.StartTime), 10, 64); err == nil {
		info.StartTimeMS = ms
	}
	if ms, err := strconv.ParseInt(strings.TrimSpace(detail.EndTime), 10, 64); err == nil {
		info.FinishTimeMS = ms
	}
	for _, w := range ws {
		switch {
		// ★ 2026-10-13 新表单：原先的「项目组」+「项目名称」变成三个**多维表格关联**控件 ——
		//   所属项目组 / 项目名称 / 项目审批负责人。
		//   - 前两个名字里仍带「项目组」「项目名称」，按名字匹配新旧实例都能读到；
		//   - 关联控件的值形态可能不是纯字符串（选项来自关联表），一律走 firstString 兜底；
		//   - 「项目审批负责人」是 contact 控件（人员），先原样收下 ID，
		//     写采购申请表前再解析成 open_id（见 resolveApproverOpenID）。
		//   顺序：审批负责人的名字里也含「项目」，所以必须排在这两个之前判断。
		case strings.Contains(w.Name, "审批负责人"):
			info.ProjectApproverID = firstString(w.Value)
		case strings.Contains(w.Name, "项目组"):
			info.ProjectGroup = firstString(w.Value)
		case strings.Contains(w.Name, "采购类别"):
			info.Category = firstString(w.Value)
		case strings.Contains(w.Name, "项目名称"):
			info.ProjectName = firstString(w.Value)
		case strings.Contains(w.Name, "多张订单"):
			// 「是否有多张订单」（2026-10-22 新增，radioV2 值是「是」/「否」）。
			// 老实例没有这个控件 → 读不到，保持空串（不参与一致性判断）。
			info.MultiOrder = strings.TrimSpace(firstString(w.Value))
		case w.Type == "fieldList":
			info.Items = parseFieldList(w.Value)
		case w.Type == "attachmentV2" && strings.Contains(w.Name, "商品图片"):
			// ★ 老实例（2026-10-14 之前）：「商品图片」是**整单一个顶层控件**。
			//   新表单已经把它挪进「费用明细」（每条明细一张）→ 这里读不到，
			//   图片由 parseFieldList 挂到各自的明细上（purchaseItem.Images）。
			info.Images = w.AttachmentURLs()
		}
	}
	if info.ProjectGroup == "" {
		return nil, fmt.Errorf("采购 %s 没有读到「所属项目组」，无法定科目/部门", short(detail.InstanceCode))
	}
	return info, nil
}

// resolveApproverOpenID 把「项目审批负责人」控件里的 ID 解析成 open_id。
//
// 为什么必须解析：采购申请表那一列是**人员**字段，写值要 open_id；
// 而审批的 contact 控件实测给的是 user_id（如 "b5821ge6"），直接写会被拒/静默落空。
// 解析不到就留空并告警 —— 空着比写一串没人认识的 ID 好。
func resolveApproverOpenID(ctx context.Context, client *feishu.Client, info *purchaseInfo) {
	if info == nil || info.ProjectApproverID == "" {
		return
	}
	ident, err := client.GetUserIdentity(ctx, info.ProjectApproverID)
	if err != nil {
		fmt.Printf("  ⚠ 「项目审批负责人」%s 解析失败（%v）→ 这一列留空\n", info.ProjectApproverID, err)
		return
	}
	info.ApproverOpenID = ident.OpenID
	info.ProjectApproverName = ident.Name
	if ident.OpenID == "" {
		fmt.Printf("  ⚠ 「项目审批负责人」%s 拿到的人没有 open_id → 这一列留空\n", info.ProjectApproverID)
	}
}

// parseFieldList 把「费用明细」解析成一行行明细。
func parseFieldList(raw json.RawMessage) []purchaseItem {
	var rows [][]struct {
		Name  string          `json:"name"`
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil
	}
	var out []purchaseItem
	for _, row := range rows {
		var it purchaseItem
		for _, sub := range row {
			// ★ 2026-10-13：表单把子控件改名成「名称（标注数量，如：轴承*3）」「金额（总价）」，
			//   所以这里**不能再用全等匹配**（旧实例仍是「名称」「金额」）——
			//   用"包含"两边都认；注意「名称（标注数量…）」里含「数量」二字，
			//   所以「数量」只认全等，绝不能用 Contains。
			switch {
			case strings.Contains(sub.Name, "名称"):
				it.Name = firstString(sub.Value)
			case strings.Contains(sub.Name, "规格"):
				it.Spec = firstString(sub.Value)
			case strings.Contains(sub.Name, "金额"):
				it.Amount = floatVal(sub.Value)
			case sub.Name == "数量":
				it.Qty = floatVal(sub.Value)
			case sub.Type == "attachmentV2" && strings.Contains(sub.Name, "商品图片"):
				// 每条明细自己的「商品图片（只能填一张）」
				it.Images = feishu.AttachmentURLsOf(sub.Value)
			}
		}
		if it.Name == "" && it.Amount == 0 {
			continue
		}
		out = append(out, it)
	}
	return out
}

// buildLedgerFields 把一条明细组装成「27 - 收支表」的一行。
//
// ★ 金额口径（用户 2026-10-12 更正）：采购表单「费用明细」里的 **金额就是总价**，
// 流水行**直接照抄**，不要再乘数量。见 ledgerAmount()。
//
// ★ 关联人（用户 2026-09-21 指出，线上表 2026-09-21 新增该列，type=11 人员）：
// 填**这行流水对应审批的提交人**，即采购审批的发起人（open_id）。
// 与「27采购申请表」的「发起人」同一个人字段写法：[]map[string]any{{"id": open_id}}。
func buildLedgerFields(cfg *config.Config, info *purchaseInfo, it purchaseItem,
	applink, mirrorID string, finishMS int64) map[string]any {

	f := map[string]any{
		cfg.Field("ledger", "direction"):        "支出",
		cfg.Field("ledger", "group"):            info.ProjectGroup,
		cfg.Field("ledger", "subject"):          cfg.SubjectForGroup(info.ProjectGroup),
		cfg.Field("ledger", "amount"):           ledgerAmount(it),
		cfg.Field("ledger", "invoice_progress"): cfg.Dict.Rules.InvoiceProgressTodo,
	}
	if info.ApplicantOID != "" {
		// 人员字段默认 user_id_type=open_id，取审批详情里的提交人 open_id。
		f[cfg.Field("ledger", "related_user")] = []map[string]any{{"id": info.ApplicantOID}}
	}
	if n := ledgerNote(info, it); n != "" {
		f[cfg.Field("ledger", "note")] = n
	}
	if applink != "" {
		// ★ 链接的 text 必须写**申请编号**（如 202609300002），不能写"查看采购审批"这种标签：
		//   这一列同时是"发票收集进度"回写流水行时的身份键（见 invoiceprogress.resolveInvoiceLedgerRows），
		//   所有行都用同一个标签 → 互相串行、把别人的流水行标成已通过（2026-10-07 实测事故）。
		f[cfg.Field("ledger", "apply_link")] = applyLinkValue(applink, info.SerialNumber)
	}
	if mirrorID != "" {
		f[cfg.Field("ledger", "purchase_link")] = []string{mirrorID}
	}
	if finishMS > 0 {
		f[cfg.Field("ledger", "occurred_at")] = finishMS
	}
	return f
}

// ledgerAmount 算流水行该写的金额 = 采购表单「费用明细」里的 **金额（总价）**。
//
// ★ 2026-10-12 用户更正：这一格填的就是**总价**（不是单价），所以直接照抄。
// 旧口径（2026-09-21）当成"单价 × 数量"，把数量 >1 的行全写大了 ——
// 数量只作为信息留在「🔗 备注」和采购申请表的「费用明细_数量」里。
func ledgerAmount(it purchaseItem) float64 {
	return it.Amount
}

// buildRequestFields 把一条费用明细组装成「27采购申请表」的一行。
//
// 字段名沿用 fields.purchase 字典（wiki 表与参考表表头逐字一致）。
// 本轮留空的列：期望交付时间 / 采购事由（新采购表单没有这两个字段）。
// 2026-09-19 用户从表里删掉了 4 列（当前处理人 / 审批节点 / 费用明细_规格 /
// 费用明细_金额-币种）→ 字典与 schema 清单同步删除，绝不能往里写（写不存在的
// 字段名会让**整行**创建失败）。
func buildRequestFields(cfg *config.Config, info *purchaseInfo, it purchaseItem, applink string) map[string]any {
	F := func(k string) string { return cfg.Field("purchase", k) }
	f := map[string]any{}
	set := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			f[F(k)] = strings.TrimSpace(v)
		}
	}
	set("project_name", info.ProjectName)
	set("category", info.Category)
	// 所属项目组（2026-09-29 用户要求同步这一列；2026-10-13 采购审批把它改名成
	// 「所属项目组」并在采购申请表里同步改名）：参考表/镜像表没有这一列，是本表独有的补充列。
	set("group", info.ProjectGroup)
	set("source_id", info.InstanceCode) // 对账/幂等键：采购实例 code
	set("apply_status", statusWord(info.Status))
	set("flow", info.ApprovalName)
	set("applicant_dept", info.ApplicantDept)
	if applink != "" {
		// 「申请编号」这一列是**身份列**：采购申请表 → 发票单「关联采购审批号」的
		// 唯一命中就是靠它（purchase_no.loadPurchaseCandidates）；写标签会让匹配失效。
		f[F("apply_link")] = applyLinkValue(applink, info.SerialNumber)
	}
	if info.StartTimeMS > 0 {
		f[F("start_time")] = info.StartTimeMS
	}
	if info.FinishTimeMS > 0 {
		f[F("finish_time")] = info.FinishTimeMS
	}
	if info.ApplicantOID != "" {
		// 人员字段：默认 user_id_type=open_id
		f[F("applicant")] = []map[string]any{{"id": info.ApplicantOID}}
	}
	// ★ 2026-10-13：「项目审批负责人」是采购审批新表单里的第三个关联控件（contact 人员），
	//   采购申请表同步新增了同名列（人员 type=11）。同样只能写 open_id；
	//   解析失败（或老实例没有这个控件）时留空，绝不写原始 user_id。
	if info.ApproverOpenID != "" {
		f[F("approver")] = []map[string]any{{"id": info.ApproverOpenID}}
	}
	set("detail_name", it.Name)
	if it.Amount != 0 {
		f[F("detail_amount")] = it.Amount
	}
	// ★ 2026-10-12 用户把「数量」从采购审批表单里删了：这一列不再登记
	//   （字典里的 fields.purchase.detail_qty 也一并去掉，purchase-request-init 不会再建它）。
	return f
}

// PurgePurchase 把一笔**作废的采购**写过的行清掉：收支表的流水行 + 采购申请表的行。
//
// ★ 2026-10-12 用户口径（清"已通过后被撤回/拒绝"的采购）：
//
//	我们的采购链路只在「已通过」时动手，一旦事后被撤回/拒绝，
//	cmd/serve 里那条 `非已通过 → 不处理` 会让它写过的行永远留着 ——
//	流水表里挂着一笔不存在的采购，采购申请表里也留着一行。
//
// 幂等：本地没有 purchase_sync 记录（我们从没写过行）时直接返回 0。
func PurgePurchase(ctx context.Context, cfg *config.Config, instanceCode string) (int, error) {
	if instanceCode == "" {
		return 0, nil
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	rec, ok, err := db.GetPurchase(ctx, instanceCode)
	if err != nil || !ok {
		return 0, err
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	targets := []struct {
		baseRole, tableKey string
		records            []string
	}{
		{config.BaseFlow, "ledger", rec.LedgerRecordIDs},
		{config.BasePurchaseRequest, "request", rec.RequestRecordIDs},
	}
	n := 0
	var errs []string
	for _, t := range targets {
		if len(t.records) == 0 {
			continue
		}
		base, ok := cfg.Base(t.baseRole)
		tbl := cfg.Table(t.baseRole, t.tableKey)
		if !ok || base.AppToken == "" || tbl == "" {
			errs = append(errs, fmt.Sprintf("%s/%s 未配置", t.baseRole, t.tableKey))
			continue
		}
		for _, id := range t.records {
			if id == "" {
				continue
			}
			if err := client.DeleteBitableRecord(ctx, base.AppToken, tbl, id); err != nil {
				errs = append(errs, fmt.Sprintf("%s 删除 %s: %v", t.tableKey, id, err))
				continue
			}
			n++
		}
	}
	// 行删完（或确认没行）才清本地留痕；否则下次补漏还能重试。
	if len(errs) == 0 {
		if err := db.DeletePurchase(ctx, instanceCode); err != nil {
			errs = append(errs, fmt.Sprintf("清本地 purchase_sync: %v", err))
		}
	}
	if len(errs) > 0 {
		return n, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return n, nil
}

// attachRequestImages 把审批「商品图片」的临时直链（24h 失效）下载并转存成
// 目标表的**附件**。多维表格附件存 file_token，长期有效。
func attachRequestImages(ctx context.Context, c *feishu.Client, cfg *config.Config,
	appToken, tableID, recordID string, urls []string) (int, error) {
	if len(urls) == 0 {
		return 0, nil
	}
	var toks []map[string]string
	for i, u := range urls {
		var buf bytes.Buffer
		res, err := c.DownloadTmpURL(ctx, u, &buf)
		if err != nil {
			return len(toks), err
		}
		name := fmt.Sprintf("商品图片-%d%s", i+1, extByContentType(res.ContentType))
		tok, err := c.UploadMedia(ctx, appToken, "bitable_image", name, buf.Bytes())
		if err != nil {
			return len(toks), err
		}
		toks = append(toks, map[string]string{"file_token": tok})
	}
	if len(toks) == 0 {
		return 0, nil
	}
	if err := c.UpdateBitableRecord(ctx, appToken, tableID, recordID,
		map[string]any{cfg.Field("purchase", "image"): toks}); err != nil {
		// ★ 2026-10-12 把"静默失败"变明确：这行 ⚠ 以前只有一句 1254068，
		//   2026-09-30/10-05/10-06/10-07 四批采购因此都缺商品图片而没人看出原因。
		return len(toks), fmt.Errorf("%w（提示：若为 URLFieldConvFail，说明线上「商品图片」列是 URL 类型，"+
			"附件写不进去 —— 请在飞书里把这列改成附件，或改 fields.purchase.image 指向一个附件列）", err)
	}
	return len(toks), nil
}

func extByContentType(ct string) string {
	ct = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	switch ct {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "application/pdf":
		return ".pdf"
	}
	return ".bin"
}

// BackfillPurchaseImages 给"已经写过采购申请表行"的采购补传商品图片（运维/测试用）：
// 用于字段类型从 URL 改成附件之后，把历史行的图补上。
func BackfillPurchaseImages(ctx context.Context, cfg *config.Config, instanceCode string) error {
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return err
	}
	defer db.Close()
	rec, ok, err := db.GetPurchase(ctx, instanceCode)
	if err != nil {
		return err
	}
	if !ok || len(rec.RequestRecordIDs) == 0 {
		return fmt.Errorf("本地没有采购 %s 的采购申请表行记录（先跑 cmd/purchase）", short(instanceCode))
	}
	prBase, ok := cfg.Base(config.BasePurchaseRequest)
	prTable := cfg.Table(config.BasePurchaseRequest, "request")
	if !ok || prTable == "" {
		return fmt.Errorf("配置缺少 bases.purchase_request")
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	detail, _, err := client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return err
	}
	info, err := parsePurchase(detail)
	if err != nil {
		return err
	}
	// ★ 2026-10-14：图片挂在明细里 → 逐行补传（第 N 条明细的图 → 第 N 行）。
	//   老实例仍是整单一个控件 → 退回旧行为：全部补到第一行。
	total := 0
	for i, recID := range rec.RequestRecordIDs {
		item := purchaseItem{}
		if i < len(info.Items) {
			item = info.Items[i]
		}
		imgs := rowImages(info, item, i)
		if len(imgs) == 0 {
			continue
		}
		n, err := attachRequestImages(ctx, client, cfg, prBase.AppToken, prTable, recID, imgs)
		if err != nil {
			return err
		}
		total += n
		fmt.Printf("  ✓ 行 %d（%s）补传 %d 张商品图片\n", i+1, recID, n)
	}
	if total == 0 {
		fmt.Println("该采购审批里没有「商品图片」，无需补传")
		return nil
	}
	fmt.Printf("✓ 已补传 %d 张商品图片 → %d 行\n", total, len(rec.RequestRecordIDs))
	return nil
}

// rowImages 决定第 i 条明细行该挂哪些商品图片。
//
// ★ 2026-10-14 用户口径：「商品图片和明细绑定，一个明细只能填一张」——
// 新表单把「商品图片（只能填一张）」放进了费用明细里，所以图片跟着明细走：
// 第 N 条明细的图只写第 N 行（第一条明细的图不再"顺带"挂给别的行）。
//
// 老实例（2026-10-14 之前提交的）图片是**整单一个顶层控件**：那种单没有
// 明细级图片，退回旧行为 —— 整单的图挂第一行（当时的口径），不影响历史数据。
func rowImages(info *purchaseInfo, it purchaseItem, i int) []string {
	if len(it.Images) > 0 {
		return it.Images
	}
	if i == 0 && info != nil {
		return info.Images
	}
	return nil
}

// ResyncPurchaseRequest 按"只填空单元格"策略补正已写过的采购申请表行
// （例如：部门解析权限后补，旧行缺的「发起人部门」）。
func ResyncPurchaseRequest(ctx context.Context, cfg *config.Config, instanceCode string) error {
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return err
	}
	defer db.Close()
	rec, ok, err := db.GetPurchase(ctx, instanceCode)
	if err != nil {
		return err
	}
	if !ok || len(rec.RequestRecordIDs) == 0 {
		return fmt.Errorf("本地没有采购 %s 的采购申请表行记录", short(instanceCode))
	}
	prBase, ok := cfg.Base(config.BasePurchaseRequest)
	prTable := cfg.Table(config.BasePurchaseRequest, "request")
	if !ok || prTable == "" {
		return fmt.Errorf("配置缺少 bases.purchase_request")
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	detail, _, err := client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return err
	}
	info, err := parsePurchase(detail)
	if err != nil {
		return err
	}
	// 补正历史行时也要把「项目审批负责人」解析成 open_id（新表单的单才有值）。
	resolveApproverOpenID(ctx, client, info)
	_, deptByID := loadDepts(ctx, client, db, cfg)
	if info.ApplicantDept == "" && detail.DepartmentID != "" {
		info.ApplicantDept = deptByID[detail.DepartmentID]
	}
	applink := buildApprovalApplink(cfg, instanceCode)

	existing, err := client.SearchBitableRecords(ctx, prBase.AppToken, prTable, nil, 500)
	if err != nil {
		return err
	}
	byID := map[string]feishu.BitableRecord{}
	for _, r := range existing {
		byID[r.RecordID] = r
	}
	updated := 0
	for i, recID := range rec.RequestRecordIDs {
		item := purchaseItem{}
		if i < len(info.Items) {
			item = info.Items[i]
		}
		desired := buildRequestFields(cfg, info, item, applink)
		old, ok := byID[recID]
		if !ok {
			fmt.Printf("  ⚠ 找不到采购申请表行 %s，跳过\n", recID)
			continue
		}
		// 只填空：不动任何已有值的单元格
		fill := blankOnly(cfg, old.Fields, desired, nil)
		if len(fill) == 0 {
			fmt.Printf("  = 行 %s 没有可补的空单元格\n", recID)
			continue
		}
		if err := client.UpdateBitableRecord(ctx, prBase.AppToken, prTable, recID, fill); err != nil {
			return fmt.Errorf("补正行 %s 失败: %w", recID, err)
		}
		updated++
		fmt.Printf("  ✓ 补正行 %s：%d 个空单元格\n", recID, len(fill))
	}
	fmt.Printf("✓ 完成，补正 %d 行\n", updated)
	return nil
}

// ResyncPurchaseLedger 按「只填空单元格」策略补正已写过的**流水行**
// （例如线上给「27 - 收支表」新增了「关联人」列，历史行要补上对应审批的提交人）。
//
// 与 ResyncPurchaseRequest 同一口径：只动空单元格，已有值一律不碰；
// 明细按「采购表单明细顺序 ↔ 本地记录的流水行顺序」一一对应。
func ResyncPurchaseLedger(ctx context.Context, cfg *config.Config, instanceCode string) error {
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return err
	}
	defer db.Close()
	rec, ok, err := db.GetPurchase(ctx, instanceCode)
	if err != nil {
		return err
	}
	if !ok || len(rec.LedgerRecordIDs) == 0 {
		return fmt.Errorf("本地没有采购 %s 的流水行记录", short(instanceCode))
	}
	flowBase, ok := cfg.Base(config.BaseFlow)
	ledgerTbl := cfg.Table(config.BaseFlow, "ledger")
	if !ok || ledgerTbl == "" || flowBase.AppToken == "" {
		return fmt.Errorf("配置缺少 flow base（feishu.bitable.bases.flow）")
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	detail, _, err := client.GetInstanceDetail(ctx, instanceCode)
	if err != nil {
		return err
	}
	info, err := parsePurchase(detail)
	if err != nil {
		return err
	}
	applink := buildApprovalApplink(cfg, instanceCode)

	existing, err := client.SearchBitableRecords(ctx, flowBase.AppToken, ledgerTbl, nil, 500)
	if err != nil {
		return err
	}
	byID := map[string]feishu.BitableRecord{}
	for _, r := range existing {
		byID[r.RecordID] = r
	}
	updated := 0
	for i, recID := range rec.LedgerRecordIDs {
		item := purchaseItem{}
		if i < len(info.Items) {
			item = info.Items[i]
		}
		desired := buildLedgerFields(cfg, info, item, applink, rec.MirrorRecordID, info.FinishTimeMS)
		if usePerPurchaseRegister(ctx, cfg, db, instanceCode) {
			// 直接开票口径：补空时也把两项默认值补上（只填空，不会覆盖登记单回写过的值）。
			applyDirectLedgerDefaults(cfg, desired)
		}
		old, ok := byID[recID]
		if !ok {
			fmt.Printf("  ⚠ 找不到流水行 %s，跳过\n", recID)
			continue
		}
		// 只填空：不动任何已有值的单元格
		fill := blankOnly(cfg, old.Fields, desired, nil)
		if len(fill) == 0 {
			fmt.Printf("  = 行 %s 没有可补的空单元格\n", recID)
			continue
		}
		if err := client.UpdateBitableRecord(ctx, flowBase.AppToken, ledgerTbl, recID, fill); err != nil {
			return fmt.Errorf("补正流水行 %s 失败: %w", recID, err)
		}
		updated++
		fmt.Printf("  ✓ 补正流水行 %s：%d 个空单元格（%s）\n", recID, len(fill), strings.Join(sortedKeys(fill), "/"))
	}
	fmt.Printf("✓ 完成，补正 %d 行\n", updated)
	return nil
}

// sortedKeys 返回 map 的键（排序，便于稳定打印）。
func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// ledgerNote 拼一条人可读的备注：项目名称 + 品名/规格/数量。
func ledgerNote(info *purchaseInfo, it purchaseItem) string {
	var parts []string
	if info.ProjectName != "" {
		parts = append(parts, info.ProjectName)
	}
	s := it.Name
	if it.Spec != "" {
		s += "(" + it.Spec + ")"
	}
	if it.Qty > 0 {
		// 用 'f' 避免 %g 把大数量写成科学计数法（1234513245 → 1.234513245e+09）
		s += " ×" + strconv.FormatFloat(it.Qty, 'f', -1, 64)
	}
	if strings.TrimSpace(s) != "" {
		parts = append(parts, s)
	}
	return strings.Join(parts, " ｜ ")
}

// createInvoiceDraft 代建「27发票收集」并退回到发起人；返回新实例 code。
func createInvoiceDraft(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, invoiceCode string, info *purchaseInfo,
	payTokens []string) (string, error) {
	// 老口径：一采购一张，幂等键就是采购实例号。
	return createInvoiceDraftWithKey(ctx, cfg, client, db, deptByName, invoiceCode, info, payTokens, info.InstanceCode)
}

// createInvoiceDraftWithKey 代建一张发票单并退回发起人。idemKey 是飞书 UUID（幂等键，
// 同一键只能建一次，冲突返回 60012）：老口径用采购实例号，一明细一张用「采购实例号-I<序号>」。
func createInvoiceDraftWithKey(ctx context.Context, cfg *config.Config, client *feishu.Client,
	db *store.DB, deptByName map[string]string, invoiceCode string, info *purchaseInfo,
	payTokens []string, idemKey string) (string, error) {

	form, notes := buildInvoiceForm(cfg, info, deptByName, payTokens)
	for _, n := range notes {
		fmt.Printf("  预填 %s\n", n)
	}

	newCode, err := client.CreateInstance(ctx, feishu.CreateInstanceRequest{
		ApprovalCode:  invoiceCode,
		UserID:        info.ApplicantID,
		Form:          form,
		UUID:          idemKey, // ★ 幂等：同一键只建一次（冲突 60012）
		AllowResubmit: true,
		// 「再次提交」会另开一张新单 → 代建单默认关掉（见 config.PurchaseToInvoice）
		AllowSubmitAgain: cfg.AllowSubmitAgain(),
	})
	if err != nil {
		return "", err
	}

	// 退回到 START：让发起人能在同一实例里补齐附件并重新提交
	det, _, err := client.GetInstanceDetail(ctx, newCode)
	if err != nil {
		return newCode, fmt.Errorf("建单成功但读详情失败（需人工退回）: %w", err)
	}
	var task *feishu.TaskItem
	for i := range det.TaskList {
		if strings.EqualFold(det.TaskList[i].Status, "PENDING") {
			task = &det.TaskList[i]
			break
		}
	}
	if task == nil {
		return newCode, fmt.Errorf("建单成功但没有 PENDING 任务可退回（需人工处理）")
	}
	if err := client.SpecifiedRollback(ctx, task.UserID, task.ID, []string{"START"},
		"请补充发票 / 订单截图后提交"); err != nil {
		return newCode, fmt.Errorf("建单成功但退回失败（需人工退回）: %w", err)
	}
	return newCode, nil
}

// buildInvoiceForm 组装代建发票单要预填的表单，并返回给人看的说明。
//
// 预填（对齐「27发票收集」的表单控件 id，见 config 字典 controls.invoice_collect）：
//
//	购买人         = 采购审批的提交人
//	物资所属部门   = 项目组经 rules.dept_alias 映射后的部门
//	名称           = <采购审批的「项目名称」> + purchase_to_invoice.name_suffix
//	                 （线上字段名是「名称（选填，采购提示）」，后缀用来标明
//	                   "这张发票单是哪笔采购带出来的"，如「测试-采购审批」）
//	物资种类       = 采购审批的「采购类别」经 rules.purchase_category_map 映射
//	资金来源       = 流水登记单的「金额来源」经 rules.fund_source_map 映射
//
// ★ 2026-11-30：发票审批单已删除「付款记录」控件 → 这里不再预填任何付款截图
//   （写已删除的控件会让建单失败；付款凭证只留在收支表的「🔗 付款/收款截图」）。
//
// ★ 2026-10-16：后两项线上代建**一直没预填**（只有批量补开脚本 cmd/invoice-backfill
// 会填）→ 12 张代建单在「报销核对」里「物资种类」空着（本人提交前它就是空的）。
// 现在补齐，映射表与补开脚本同一套（见 invoicebackfill.materialTypeText）。
//
// 取不到值的控件**不写**（留空让发起人自己填），不写空串占位。
// 纯函数：不碰网络，便于单测覆盖。
func buildInvoiceForm(cfg *config.Config, info *purchaseInfo,
	deptByName map[string]string, payTokens []string) (form []map[string]any, notes []string) {

	form = []map[string]any{}
	if id := cfg.Control(config.RoleInvoiceCollect, "buyer"); id != "" && info.ApplicantID != "" {
		form = append(form, map[string]any{"id": id, "type": "contact", "value": []string{info.ApplicantID}})
		notes = append(notes, fmt.Sprintf("购买人 = %s", info.ApplicantID))
	}
	if id := cfg.Control(config.RoleInvoiceCollect, "departments"); id != "" {
		deptName := cfg.DeptAlias(info.ProjectGroup)
		if od := deptByName[deptName]; od != "" {
			form = append(form, map[string]any{"id": id, "type": "department",
				"value": []map[string]any{{"open_id": od}}})
			notes = append(notes, fmt.Sprintf("物资所属部门 = %s（%s）", deptName, od))
		} else {
			notes = append(notes, fmt.Sprintf("⚠ 项目组 %s（别名 %s）解析不到部门 open_department_id，物资所属部门留空",
				info.ProjectGroup, deptName))
		}
	}
	// ★ 2026-11-30 用户口径：发票审批单不再有「付款记录」控件（已从表单删除），
	//   所以这里**不再预填付款截图**；旧口径带过来的转账截图也别写（写已删除的控件
	//   会让整张单创建失败 1390001）。付款凭证只留在收支表的「🔗 付款/收款截图」。
	if id := cfg.Control(config.RoleInvoiceCollect, "material_type"); id != "" {
		// 判不出（如「采购类别=其他」、老实例没读到类别）就留空 —— 宁留空不猜。
		text := cfg.Dict.Rules.PurchaseCategoryMap[info.Category]
		if text == "" && info.Category != "" {
			// 「同名照抄」：采购类别与发票单「物资种类」的选项**逐字相同**时直接用
			// （2026-11-23：机械外购件 / 视觉物资 这类在两边同名，属于照抄不是推断）。
			if cfg.OptionValue(config.RoleInvoiceCollect, "物资种类", info.Category) != "" {
				text = info.Category
			}
		}
		if text != "" {
			if v := cfg.OptionValue(config.RoleInvoiceCollect, "物资种类", text); v != "" {
				form = append(form, map[string]any{"id": id, "type": "radioV2", "value": v})
				notes = append(notes, fmt.Sprintf("物资种类 = %s（采购类别=%s）", text, info.Category))
			} else {
				notes = append(notes, fmt.Sprintf("⚠ 物资种类 %q 在字典 options 里没有 value，留空", text))
			}
		} else if info.Category != "" {
			notes = append(notes, fmt.Sprintf("物资种类：采购类别 %q 没有映射，留空由提交人自己选", info.Category))
		}
	}
	if id := cfg.Control(config.RoleInvoiceCollect, "fund_source"); id != "" {
		text := cfg.Dict.Rules.FundSourceMap[info.LedgerFundSource]
		if text == "" && info.LedgerFundSource == "" && info.WorkingCapital == "是" {
			// 新登记表单没有「金额来源」，只有「是否走流动资金」。
			// 用户 2026-11-23 口径：是 → 流动资金；否 → 留空（个人/老师垫付分不清，不猜）。
			text = "流动资金"
		}
		if text != "" {
			if v := cfg.OptionValue(config.RoleInvoiceCollect, "资金来源", text); v != "" {
				form = append(form, map[string]any{"id": id, "type": "radioV2", "value": v})
				src := info.LedgerFundSource
				if src == "" {
					src = "是否走流动资金=是"
				}
				notes = append(notes, fmt.Sprintf("资金来源 = %s（%s）", text, src))
			} else {
				notes = append(notes, fmt.Sprintf("⚠ 资金来源 %q 在字典 options 里没有 value，留空", text))
			}
		} else if info.LedgerFundSource != "" {
			notes = append(notes,
				fmt.Sprintf("资金来源：金额来源 %q 没有映射，留空由提交人自己选", info.LedgerFundSource))
		}
	}
	if id := cfg.Control(config.RoleInvoiceCollect, "name"); id != "" {
		if v := invoiceName(cfg, info); v != "" {
			form = append(form, map[string]any{"id": id, "type": "input", "value": v})
			notes = append(notes, fmt.Sprintf("名称 = %s", v))
		} else {
			notes = append(notes, "⚠ 采购审批的「费用明细」没有名称，发票单名称留空")
		}
	}
	return form, notes
}

// invoiceName 拼发票单「名称（选填，采购提示）」：<费用明细里的名称> + 配置后缀
// （默认「-采购审批」）。
//
// 用户 2026-09-19 定：取**费用明细的名称**（不是采购审批的「项目名称」），
// 因为收票人要对的是"买了什么"。多条明细用逗号连接；一个名称都没有 → 返回空串 = 不填。
func invoiceName(cfg *config.Config, info *purchaseInfo) string {
	var names []string
	seen := map[string]bool{}
	for _, it := range info.Items {
		n := strings.TrimSpace(it.Name)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		names = append(names, n)
	}
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, ",") + cfg.Dict.PurchaseToInvoice.NameSuffix
}

// notifyApplicant 告诉发起人：已代建、请补齐并提交。
//
// ★ 失败不能静默（2026-09-21 实测教训）：硬件组那单采购通过后提交人**没收到提醒** ——
// 原因是机器人（应用）的**可用范围**不含该提交人，飞书返回
//
//	HTTP 400 code=230013 msg=Bot has NO availability to this user.
//
// 这是飞书开发者后台的设置（不是代码能改的），但至少要做到：① 日志里说清怎么根治；
// ② 退而通知管理员（管理员必然在可用范围内），别让"该提醒谁"这件事凭空消失。
func notifyApplicant(ctx context.Context, cfg *config.Config, client *feishu.Client,
	info *purchaseInfo, invoiceCode, note string) error {
	if info.ApplicantID == "" {
		return fmt.Errorf("采购实例没有提交人 user_id，无法通知")
	}
	link := buildApprovalApplink(cfg, invoiceCode)
	intro := fmt.Sprintf("【发票收集】采购审批「%s」已通过，已为你创建「27发票收集」审批。", info.ProjectName)
	if note != "" {
		intro = fmt.Sprintf("【发票收集】采购审批「%s」的发票单已重新创建。\n%s", info.ProjectName, note)
	}
	text := fmt.Sprintf("%s\n"+
		"请补充发票 / 订单截图后提交（不用填付款记录）：\n%s\n\n"+
		"⚠ 这张单在飞书里**显示「审批中」是正常的**（它是「退回发起人待重提」，不是等审批人）。\n"+
		"填法：飞书 →「待办」→ 找到这张「27发票收集」→ 点开 → 补附件 → 点**「提交」**。\n"+
		"不要用「再次提交」：那会**另开一张新单**，原单会一直挂着（同一笔发票会被记两次）。",
		intro, link)
	return sendWithAdminFallback(ctx, cfg, client, info.ApplicantID, text,
		fmt.Sprintf("采购「%s」已通过并已代建发票单，请手动提醒他：在飞书「待办」里点开这张单、补齐"+
			"发票/订单截图后点「提交」（不用填付款记录、不要再开一张新单）：\n%s",
			info.ProjectName, link))
}

// sendWithAdminFallback 给某人发私信；失败时（典型是 230013 机器人可用范围不含此人）
// 打印根治路径并改用管理员兜底，保证"该提醒谁"这件事不会凭空消失。
//
// fallbackHint 是发给管理员的正文（复用同一个上下文）。
func sendWithAdminFallback(ctx context.Context, cfg *config.Config, client *feishu.Client,
	userID, text, fallbackHint string) error {

	if userID == "" {
		return fmt.Errorf("收件人 user_id 为空，无法通知")
	}
	err := client.SendTextMessage(ctx, "user_id", userID, text)
	if err == nil {
		return nil
	}
	fmt.Printf("  ⚠ 通知 %s 失败（不影响流程）: %v\n", userID, err)
	if strings.Contains(err.Error(), "230013") {
		fmt.Println("     ↳ 机器人可用范围不含该用户：飞书开发者后台 → 该应用 → 机器人/可用范围，" +
			"把该用户（或其部门）加进去")
	}
	admin := cfg.Feishu.AdminUserID
	if admin == "" || admin == userID {
		return err
	}
	warn := fmt.Sprintf("⚠ 无法私信提醒（user_id=%s）。\n%s\n\n飞书返回：%v", userID, fallbackHint, err)
	if e2 := client.SendTextMessage(ctx, "user_id", admin, warn); e2 != nil {
		fmt.Printf("  ⚠ 改通知管理员也失败: %v\n", e2)
	} else {
		fmt.Printf("  ✓ 已改通知管理员（user_id=%s）\n", admin)
	}
	return err
}

// RemindInvoiceDraft 运维入口：把「请补齐并提交」的提醒**重发**给发票单的提交人。
//
// 用途：① 之前因机器人可用范围（230013）发失败，修好权限后补发；② 提交人说没收到时重发。
// 若该发票单不是采购派生的（本地 purchase_sync 没有映射），返回错误。
func RemindInvoiceDraft(ctx context.Context, cfg *config.Config, invoiceInstanceCode string) error {
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	p, ok, err := db.PurchaseByInvoice(ctx, invoiceInstanceCode)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("发票单 %s 不是采购派生的（本地 purchase_sync 里没有映射）", short(invoiceInstanceCode))
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	det, _, err := client.GetInstanceDetail(ctx, p.PurchaseInstanceCode)
	if err != nil {
		return fmt.Errorf("读采购实例 %s 失败: %w", short(p.PurchaseInstanceCode), err)
	}
	info, err := parsePurchase(det)
	if err != nil {
		return err
	}
	fmt.Printf("▶ 重发提醒：采购 %s（%s）→ 提交人 %s\n",
		short(p.PurchaseInstanceCode), info.ProjectName, info.ApplicantID)
	return notifyApplicant(ctx, cfg, client, info, invoiceInstanceCode, "")
}

// writeDeniedHint 写被拒时补一句"本应用在该文档的角色"，省得反复猜。
// 实测最常见的坑：把应用加成了「可阅读(view)」而不是「可编辑(edit)」。
func writeDeniedHint(ctx context.Context, c *feishu.Client, cfg *config.Config,
	appToken string, err error) string {
	if err == nil || !(strings.Contains(err.Error(), "91403") || strings.Contains(err.Error(), "Forbidden")) {
		return ""
	}
	role := "未在协作者列表里"
	members, e := c.ListPermissionMembers(ctx, appToken, "bitable")
	if e != nil {
		role = "查询失败: " + e.Error()
	} else {
		found := false
		for _, m := range members {
			if m.MemberType == "appid" && m.MemberID == cfg.Feishu.AppID {
				role, found = m.Perm, true
			}
		}
		if !found {
			role = "未在协作者列表里"
		}
	}
	return fmt.Sprintf("\n  ⚠ 本应用（%s）在该 base 的协作者角色 = %s；写记录需要 edit（可编辑）。"+
		"\n     多维表格：在该文档「分享 / 协作者」里把应用改成【可编辑】。"+
		"\n     若这是知识库(wiki)里的文档：权限挂在知识库空间上 —— 知识库 → 设置 → 成员管理 → 添加应用为【可编辑】。",
		cfg.Feishu.AppID, role)
}

// loadDepts 汇总"部门名 ↔ open_department_id / department_id"对照：
// config 字典 + 本地学到的 + 通讯录（有 contact:department.base:readonly 时）。
// 通讯录结果会 learn 进本地，之后即使没网络也能解析。
func loadDepts(ctx context.Context, client *feishu.Client, db *store.DB,
	cfg *config.Config) (byName, byID map[string]string) {

	byName = map[string]string{}
	byID = map[string]string{}
	for n, od := range cfg.Dict.DeptMap {
		if n != "" && od != "" {
			byName[n] = od
		}
	}
	if db != nil {
		if m, err := db.AllDepts(ctx); err == nil {
			for od, n := range m {
				if n == "" {
					continue
				}
				byID[od] = n
				if _, ok := byName[n]; !ok {
					byName[n] = od
				}
			}
		}
	}
	items, err := client.ListDepartments(ctx, "0")
	if err != nil {
		return byName, byID
	}
	for _, d := range items {
		if d.Name == "" || d.OpenDepartmentID == "" {
			continue
		}
		byName[d.Name] = d.OpenDepartmentID
		byID[d.OpenDepartmentID] = d.Name
		if d.DepartmentID != "" {
			byID[d.DepartmentID] = d.Name
		}
		if db != nil {
			_ = db.LearnDept(ctx, d.OpenDepartmentID, d.Name)
		}
	}
	return byName, byID
}

// findMirrorRecord 在采购镜像表里按 SourceID 找到对应审批实例的那一行（只读）。
func findMirrorRecord(ctx context.Context, cfg *config.Config, c *feishu.Client, appToken, tableID, instanceCode string) (*feishu.BitableRecord, error) {
	recs, err := c.SearchBitableRecords(ctx, appToken, tableID, nil, 500)
	if err != nil {
		return nil, err
	}
	sourceField := cfg.Field("purchase", "source_id")
	if sourceField == "" {
		sourceField = "SourceID"
	}
	for i := range recs {
		sid := textOfField(recs[i].Fields[sourceField])
		if sid == "" {
			continue
		}
		if code := instanceCodeFromSourceID(sid); code != "" &&
			(strings.HasPrefix(code, instanceCode) || strings.HasPrefix(instanceCode, code)) {
			return &recs[i], nil
		}
	}
	return nil, nil
}

// instanceCodeFromSourceID 从镜像表 SourceID（base64）里解出审批实例 code。
//
// 实测：base64 解出来形如
//
//	7685…:1D251D53-…-1:fb20…:1（真实实例号与序号已截断）
//
// 第二段去掉尾部 "-<序号>" 就是实例 code。
func instanceCodeFromSourceID(sid string) string {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sid))
	if err != nil {
		return ""
	}
	segs := strings.Split(string(b), ":")
	if len(segs) < 2 {
		return ""
	}
	part := segs[1]
	if i := strings.LastIndex(part, "-"); i > 0 {
		if _, err := strconv.Atoi(part[i+1:]); err == nil {
			return part[:i]
		}
	}
	return part
}

// buildApprovalApplink 拼审批原单深链（与 extract.go 的 buildMeta 同一口径）。
func buildApprovalApplink(cfg *config.Config, instanceCode string) string {
	return fmt.Sprintf("https://applink.feishu.cn/client/mini_program/open?mode=appCenter&appId=%s"+
		"&width=1136&height=750&path=pc%%2Fpages%%2Fin-process%%2Findex%%3FinstanceId%%3D%s",
		resolveApprovalAppID(cfg), instanceCode)
}

// ── 取值小工具 ──

// strVal 兼容"纯字符串"和"数值"两种 JSON 值。
func strVal(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return ""
}

func floatVal(raw json.RawMessage) float64 {
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return v
		}
	}
	return 0
}

// intOfField 把多维表格日期字段读成 Unix 毫秒。
func intOfField(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return v
		}
	}
	return 0
}
