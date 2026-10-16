// purchase_no.go —— 给一张「27发票收集」单找出它对应的**采购审批号**。
//
// 用户 2026-10-05 的要求：核对表加一列「关联采购审批号」——发票行要能指回采购审批
// （那两张已核对的行没有提交人，只有靠这个才追得到是哪笔采购）。
//
// 两条路，按可靠度排序：
//
//	① 精确：本地 purchase_sync 记着"这张发票单是那笔采购代建的"
//	   （invoice_instance_code → purchase_instance_code）。再分两支取"申请编号"：
//	     ①a 镜像行的「申请编号」——只有 notify 模式的采购有镜像行（实测全空）；
//	     ①b **采购申请表**行的「申请编号」——线上代建走这支，2026-10-16 补上。
//	② 唯一命中：本人**自建**的发票单没有本地链路，就用
//	   「物资所属部门 + 图读金额」去「27采购申请表」里找 —— **必须唯一命中**，
//	   否则留空（宁可空着，也不把发票挂到别人那笔采购上）。
package pipeline

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// purchaseCandidate 是"唯一命中"用的候选（来自 27采购申请表）。
type purchaseCandidate struct {
	Serial     string // 申请编号（如 202609070001）
	Group      string // 项目组
	Amount     float64
	DetailName string
}

// resolvePurchaseApprovalNo 就地写入 m.Meta.PurchaseNo（拿不到就留空）。
//
// 失败不报错、不中断抽取：这一列是"溯源锦上添花"，不该让整个抽取失败。
func resolvePurchaseApprovalNo(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, m *Manifest) {

	if m == nil || m.Meta == nil || m.Meta.PurchaseNo != "" {
		return
	}

	// ① 精确链路：本地库记得这张发票单是谁代建的
	if serial := purchaseNoFromDB(ctx, cfg, c, db, m.InstanceCode); serial != "" {
		m.Meta.PurchaseNo = serial
		fmt.Printf("      · 关联采购审批号 = %s（本地 purchase_sync 直连）\n", serial)
		return
	}

	// ①.5 按流水行代建的单：uuid = `invoice-backfill-<流水行 record_id>`（cmd/invoice-backfill 定的）
	//     → 读那条流水行的「🔗 关联申请单ID」→ 真编号。
	//
	// ★ 2026-10-12 加：这条路不依赖 OCR/金额。原来看不出发票单是从哪条流水行建的，
	//   一旦图被"重复报销"拦下（图读金额为空）就只能留空 —— 实测 1FB86021（202610050002）
	//   就因此没写上 202608210001。
	if serial := purchaseNoFromBackfillUUID(ctx, cfg, c, m.Meta.UUID); serial != "" {
		m.Meta.PurchaseNo = serial
		fmt.Printf("      · 关联采购审批号 = %s（按流水行代建单回溯）\n", serial)
		return
	}

	// ② 唯一命中：部门 + 图读金额
	group := firstGroup(m.Meta.Departments, cfg)
	amount := invoiceAmountYuan(m)
	if group == "" || amount == 0 {
		return
	}
	cands, err := loadPurchaseCandidates(ctx, cfg, c)
	if err != nil || len(cands) == 0 {
		return
	}
	serial, ok := matchPurchaseCandidate(cands, group, amount, detailNameOf(m))
	if !ok || !looksLikeApplySerial(serial) {
		// 拿不到**真编号**就不写：把按钮文案写进"编号"列，会顺着身份键串到
		// 别人的流水行上（2026-10-07 EA990239 事故）。
		if ok {
			fmt.Printf("      ⚠ 唯一命中的候选编号不是申请编号（%q）→ 留空\n", serial)
		}
		return
	}
	m.Meta.PurchaseNo = serial
	fmt.Printf("      · 关联采购审批号 = %s（部门 %s + 金额 %.2f 唯一命中）\n", serial, group, amount)
}

// purchaseNoFromBackfillUUID 从"我们建单时给的 uuid"回溯流水行，取它的采购申请编号。
//
// 只有 `cmd/invoice-backfill` 建的单有这种 uuid（`invoice-backfill-<record_id>`）；
// 客户端自建单 uuid 是飞书生成的随机串，这里自然返回空。
func purchaseNoFromBackfillUUID(ctx context.Context, cfg *config.Config, c *feishu.Client, uuid string) string {
	const prefix = "invoice-backfill-"
	u := strings.TrimSpace(uuid)
	if len(u) <= len(prefix) || !strings.EqualFold(u[:len(prefix)], prefix) {
		return ""
	}
	recordID := u[len(prefix):]
	base, ok := cfg.Base(config.BaseFlow)
	if !ok || base.AppToken == "" {
		return ""
	}
	tbl := cfg.Table(config.BaseFlow, "ledger")
	if tbl == "" || c == nil || recordID == "" {
		return ""
	}
	rec, err := c.GetBitableRecord(ctx, base.AppToken, tbl, recordID)
	if err != nil {
		// 「这张流水行不存在」= uuid 里那个 id 已经不在当前收支表里（老单是从
		// 「历史同步-260928」那张表建的，id 早失效）→ 静默留空，不算异常。
		// 2026-10-16 实测：10-05 那批补开单的 uuid 全是这种失效 id，
		// 每个实例刷一屏 ⚠ 只会淹掉真正有用的日志。
		if strings.Contains(err.Error(), "RecordIdNotFound") {
			return ""
		}
		fmt.Printf("      ⚠ 按流水行 %s 回溯失败（关联采购审批号留空）: %v\n", short(recordID), err)
		return ""
	}
	serial := newApplySerialResolver(c).serialOfRaw(ctx, rec.Fields[cfg.Field("ledger", "apply_link")])
	if serial == "" {
		return ""
	}
	return serial
}

// purchaseNoFromDB 走本地库的精确链路：发票实例 → 采购实例 → 申请编号。
//
// 取"申请编号"有两支：镜像行（①a，只有 notify 模式有）与**采购申请表行**（①b，
// 线上代建走这支，见文件头）。
func purchaseNoFromDB(ctx context.Context, cfg *config.Config, c *feishu.Client,
	db *store.DB, invoiceInstance string) string {

	if db == nil || invoiceInstance == "" || c == nil || cfg == nil {
		return ""
	}
	p, ok, err := db.PurchaseByInvoice(ctx, invoiceInstance)
	if err != nil || !ok {
		return ""
	}
	// ①a 镜像行：**notify 模式**的采购才有（那种采购我们不写流水行，只写镜像）
	if p.MirrorRecordID != "" {
		base, ok := cfg.Base(config.BaseFlow)
		if ok && base.AppToken != "" {
			if tbl := cfg.Table(config.BaseFlow, "purchase"); tbl != "" {
				if rec, err := c.GetBitableRecord(ctx, base.AppToken, tbl, p.MirrorRecordID); err == nil {
					if serial := newApplySerialResolver(c).
						serialOfRaw(ctx, rec.Fields[cfg.Field("purchase", "apply_link")]); serial != "" {
						return serial
					}
				} else {
					fmt.Printf("      ⚠ 读镜像行 %s 失败（继续试采购申请表）: %v\n", p.MirrorRecordID, err)
				}
			}
		}
	}

	// ①b **采购申请表**行：线上代建（采购→登记→开票）走的是这条。
	//
	// ★ 2026-10-16 修：`purchase_sync.mirror_record_id` 对**全部** 18 张代建单都是空的
	//   （镜像行只在 notify 模式写），所以 ①a 从来没生效过；加上 ①.5 只认
	//   `invoice-backfill-…` 的 uuid，导致代建单的「关联采购审批号」只能靠
	//   "部门+金额唯一命中"去撞 —— 缺件/未提交的单没有金额，直接留空（实测 24/34 空）。
	//   采购申请表是我们自己写的，它的「申请编号」就是权威值，直接读。
	base, ok := cfg.Base(config.BasePurchaseRequest)
	if !ok || base.AppToken == "" {
		return ""
	}
	tbl := cfg.Table(config.BasePurchaseRequest, "request")
	if tbl == "" {
		return ""
	}
	resolver := newApplySerialResolver(c)
	for _, id := range p.RequestRecordIDs {
		if strings.TrimSpace(id) == "" {
			continue
		}
		rec, err := c.GetBitableRecord(ctx, base.AppToken, tbl, id)
		if err != nil {
			fmt.Printf("      ⚠ 读采购申请表行 %s 失败（关联采购审批号留空）: %v\n", short(id), err)
			continue
		}
		if serial := resolver.serialOfRaw(ctx, rec.Fields[cfg.Field("purchase", "apply_link")]); serial != "" {
			fmt.Printf("      · 关联采购审批号 = %s（采购申请表行直读）\n", serial)
			return serial
		}
	}
	return ""
}

// PurchaseNoBackfillOptions 是「关联采购审批号」回填任务的入参。
type PurchaseNoBackfillOptions struct {
	CfgPath string
	DryRun  bool
	Force   bool // 已经有值的也重算（默认只补空的）
}

// BackfillPurchaseNo 给「关联采购审批号」还空着的发票单重算这一列（本地库 + 核对表那一格）。
//
// 什么时候需要：2026-10-16 之前这条链路对**线上代建**是死的 ——
// `purchase_sync.mirror_record_id` 全空（镜像行只有 notify 模式才写），uuid 又不是
// `invoice-backfill-…`，于是只剩"部门+图读金额唯一命中"能撞，缺件/未提交的单没有金额，
// 直接留空（实测 24/34 行空）。取值链路已修（见 purchaseNoFromDB 的 ①b），
// 但**已经存在**的行不会自己变 —— 重跑 `-once` 会被"已处理过，跳过"挡住，
// 强行走一遍抽取又要重新下载+识别全部附件。这个任务只重算这一列，
// 并按 `review_record_ids` 精确写回那一个单元格，最省事也最安全。
func BackfillPurchaseNo(opts PurchaseNoBackfillOptions) error {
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
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	base, _ := cfg.Base(config.BaseReview)
	appToken, tableID := base.AppToken, cfg.Table(config.BaseReview, "review")
	hdr := cfg.Field(config.BaseReview, "purchase_approval_no")

	insts, err := db.SyncInstances(ctx, 0)
	if err != nil {
		return fmt.Errorf("读本地库失败: %w", err)
	}
	var resolved, written, unresolved, noRow int
	for _, inst := range insts {
		sub := inst.Sub
		if sub.PurchaseApprovalNo != "" && !opts.Force {
			continue
		}
		serial := purchaseNoFromDB(ctx, cfg, client, db, sub.InstanceCode)
		if serial == "" {
			// 兜底：`cmd/invoice-backfill` 建的单 uuid = `invoice-backfill-<流水行 record_id>`
			// → 读那条流水行的「🔗 关联申请单ID」拿真编号（同样不猜）。
			if det, _, derr := client.GetInstanceDetail(ctx, sub.InstanceCode); derr == nil {
				if s := purchaseNoFromBackfillUUID(ctx, cfg, client, det.UUID); s != "" {
					serial = s
					fmt.Printf("      · 关联采购审批号 = %s（按流水行代建单回溯）\n", s)
				}
			}
		}
		if serial == "" {
			unresolved++
			continue
		}
		resolved++
		fmt.Printf("  · %s → %s\n", short(sub.InstanceCode), serial)
		if len(sub.ReviewRecordIDs) == 0 {
			noRow++
		}
		if opts.DryRun {
			continue
		}
		sub.PurchaseApprovalNo = serial
		if err := db.UpdateSubmissionMeta(ctx, sub); err != nil {
			fmt.Printf("    ⚠ 本地库回写失败: %v\n", err)
			continue
		}
		if appToken == "" || tableID == "" || hdr == "" {
			continue
		}
		for _, id := range sub.ReviewRecordIDs {
			// 「关联采购审批号」是 URL 字段：写纯字符串会被拒（1254068 URLFieldConvFail）。
			fields := map[string]any{hdr: applyLinkValue("http://"+serial, serial)}
			if err := client.UpdateBitableRecord(ctx, appToken, tableID, id, fields); err != nil {
				fmt.Printf("    ⚠ 写核对行 %s 失败: %v\n", short(id), err)
				continue
			}
			// 写表也是"服务写入"，进同一条哈希链（见 reviewaudit.go）。
			noteServiceWriteFields(ctx, db, cfg, id, sub.InstanceCode, fields)
			written++
		}
	}
	dryNote := ""
	if opts.DryRun {
		dryNote = "（dry-run：没写）"
	}
	fmt.Printf("\n关联采购审批号回填：解析出 %d 单，写入 %d 行；判不出 %d 单，本地库里没有核对行 %d 单%s\n",
		resolved, written, unresolved, noRow, dryNote)
	return nil
}

// loadPurchaseCandidates 读「27采购申请表」全部行（26 行量级，一次调用）。
func loadPurchaseCandidates(ctx context.Context, cfg *config.Config, c *feishu.Client) ([]purchaseCandidate, error) {
	base, ok := cfg.Base(config.BasePurchaseRequest)
	if !ok || base.AppToken == "" {
		return nil, fmt.Errorf("配置缺少 bases.purchase_request")
	}
	tbl := cfg.Table(config.BasePurchaseRequest, "request")
	if tbl == "" {
		return nil, fmt.Errorf("配置缺少 bases.purchase_request.tables.request")
	}
	F := func(k string) string { return cfg.Field("purchase", k) }
	recs, err := c.SearchBitableRecordsAll(ctx, base.AppToken, tbl, feishu.SearchOptions{
		PageSize:   500,
		FieldNames: []string{F("apply_link"), F("group"), F("detail_amount"), F("detail_name")},
	})
	if err != nil {
		return nil, err
	}
	out := make([]purchaseCandidate, 0, len(recs))
	resolver := newApplySerialResolver(c)
	for _, r := range recs {
		// 「申请编号」列是身份键：文本是编号就直接用，是"查看采购审批"这类文案时
		// 顺着链接里的实例 code 查审批实例的 serial_number（历史行就是这么写的）。
		serial := resolver.serialOfRaw(ctx, r.Fields[F("apply_link")])
		if serial == "" {
			continue
		}
		out = append(out, purchaseCandidate{
			Serial:     serial,
			Group:      textOfField(r.Fields[F("group")]),
			Amount:     floatVal(r.Fields[F("detail_amount")]),
			DetailName: textOfField(r.Fields[F("detail_name")]),
		})
	}
	return out, nil
}

// matchPurchaseCandidate 在候选里按（项目组 + 金额）找**唯一**一笔。
//
// 多笔同组同金额时，用费用明细名做最后一道收敛（字符串包含，任一方向）。
// 还是不唯一 → 不猜，返回 false。
func matchPurchaseCandidate(cands []purchaseCandidate, group string, amount float64,
	detailName string) (string, bool) {

	var hits []purchaseCandidate
	for _, c := range cands {
		if c.Group != group {
			continue
		}
		if !amountEqual(c.Amount, amount) {
			continue
		}
		hits = append(hits, c)
	}
	if len(hits) == 1 {
		return hits[0].Serial, true
	}
	if len(hits) > 1 && detailName != "" {
		// ① 先用**完全相等**（最可靠：代建时写的就是 <费用明细名>-采购审批）
		var exact []purchaseCandidate
		for _, c := range hits {
			if c.DetailName != "" && strings.EqualFold(strings.TrimSpace(c.DetailName), detailName) {
				exact = append(exact, c)
			}
		}
		if len(exact) == 1 {
			return exact[0].Serial, true
		}
		// ② 再退到"包含"关系，但要求**最具体的那一条严格更长**
		//    （否则 "mgn9滑块" 会同时命中 "mgn9滑块加长版"，等于没收敛）
		var narrowed []purchaseCandidate
		for _, c := range hits {
			if c.DetailName == "" {
				continue
			}
			if strings.Contains(detailName, c.DetailName) || strings.Contains(c.DetailName, detailName) {
				narrowed = append(narrowed, c)
			}
		}
		if best, ok := mostSpecific(narrowed); ok {
			return best, true
		}
	}
	return "", false
}

// mostSpecific 在一组候选里挑"品名最具体"的那一条：只有当最长的那条
// **严格长于**其余全部（且唯一）时才认，否则返回 false（不猜）。
func mostSpecific(cands []purchaseCandidate) (string, bool) {
	if len(cands) == 0 {
		return "", false
	}
	best := cands[0]
	strictlyLonger := true
	for _, c := range cands[1:] {
		switch {
		case len([]rune(c.DetailName)) > len([]rune(best.DetailName)):
			best = c
			strictlyLonger = true
		case c.DetailName == best.DetailName || len([]rune(c.DetailName)) == len([]rune(best.DetailName)):
			strictlyLonger = false
		}
	}
	if len(cands) == 1 || strictlyLonger {
		return best.Serial, true
	}
	return "", false
}

// amountEqual 金额比较：元为单位，容忍 1 分（与 config.matching 的口径一致）。
func amountEqual(a, b float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < 0.005
}

// firstGroup 取「物资所属部门」的第一个（表单是多选，这里只拿第一个当项目组）。
func firstGroup(depts []string, cfg *config.Config) string {
	for _, d := range depts {
		if d = strings.TrimSpace(d); d != "" {
			return d
		}
	}
	return ""
}

// invoiceAmountYuan 取本单第一张发票的图读金额（元）。
func invoiceAmountYuan(m *Manifest) float64 {
	for _, f := range m.Files {
		if f.Kind != "invoice" {
			continue
		}
		if cents := evidenceAmountCent(&f); cents != nil {
			return float64(*cents) / 100
		}
	}
	return 0
}

// detailNameOf 取本单可用于收敛的"品名"：优先表单里的物资名称，否则用发票销方之外的
// 信息都没有 —— 返回空串表示没有可用的品名。
func detailNameOf(m *Manifest) string {
	if m.Meta == nil {
		return ""
	}
	if n := strings.TrimSpace(m.Meta.MaterialName); n != "" {
		return n
	}
	// 「27发票收集」表单没有「物资名称」控件，只有「名称（选填，采购提示）」——
	// 代建时我们往里写的是 <费用明细名>-采购审批，正好可以用来收敛。
	return strings.TrimSpace(m.Meta.InvoiceNameHint)
}

// evidenceAmountCent 从抽取结果里取含税金额（分）。精确通道优先（它是确定性的）。
func evidenceAmountCent(f *FileMeta) *int64 {
	if f.Exact != nil && f.Exact.AmountCent != nil {
		return f.Exact.AmountCent
	}
	if f.OCR != nil && f.OCR.AmountInclTaxCent != nil {
		return f.OCR.AmountInclTaxCent
	}
	return nil
}
