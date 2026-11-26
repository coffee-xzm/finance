// Command archive 把源表里【人工审核=通过 且 未归档】的行复制到整合表。
//
// 这是人工审核闭环的最后一步：机器写源表 → 人在源表点「通过」→ 本命令归档。
//
// 三个设计取舍：
//  1. **复制而非移动**：源表保留全部痕迹（审计要求 append-only）；
//  2. **幂等靠源表的 `已归档` 复选框**：先复制、再回写标记；重复运行不会重复归档；
//  3. **只读人改的字段，绝不写 `人工审核`/`审核备注`**：服务与人分工明确，避免互相覆盖。
//
// 用法：
//
//	go run ./cmd/archive -dry-run    # 只列出待归档
//	go run ./cmd/archive             # 真归档
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// writable 把"读出来的字段值"转成"能写回去的字段值"。
//
// ★ 为什么需要：飞书**读**文本字段返回的是富文本片段数组
// `[{"text":"兴化市永超五金制品有限公司","type":"text"}]`，
// 而**写**文本字段需要纯字符串。直接把数组写回去会报
// `1254060 TextFieldConvFail`（实测踩过）。
//
// 其它形态：人员/多选返回 [{"name":...}]，数字/日期返回标量 —— 分别处理。
func writable(v json.RawMessage) any {
	var segs []map[string]any
	if json.Unmarshal(v, &segs) == nil {
		// 文本片段：拼回字符串
		var sb strings.Builder
		allText := true
		for _, seg := range segs {
			t, ok := seg["text"].(string)
			if !ok {
				allText = false
				break
			}
			sb.WriteString(t)
		}
		if allText {
			return sb.String()
		}
		// 非纯文本数组（如多选/人员）：原样返回（写回多选需要字符串数组）
		return segs
	}
	var anyVal any
	if json.Unmarshal(v, &anyVal) == nil {
		return anyVal
	}
	return nil
}

// carryFields 是从源表复制到整合表的字段（其余留在源表作为过程痕迹）。
// 字段名从 config 字典取，避免 Go 常量与线上表头各写一份（docs/archive/30-review/33 §3）。
func carryFields(cfg *config.Config) []string {
	return []string{
		cfg.Field(config.BaseReview, "instance_no"),
		cfg.Field(config.BaseReview, "invoice_no"),
		cfg.Field(config.BaseReview, "purchase_approval_no"),
		cfg.Field(config.BaseReview, "applink"),
		cfg.Field(config.BaseReview, "departments"),
		cfg.Field(config.BaseReview, "material_type"),
		cfg.Field(config.BaseReview, "buyer"),
		cfg.Field(config.BaseReview, "fund_source"),
		cfg.Field(config.BaseReview, "is_alipay"),
		cfg.Field(config.BaseReview, "amount"),
		cfg.Field(config.BaseReview, "tax"),
		cfg.Field(config.BaseReview, "invoice_date"),
		cfg.Field(config.BaseReview, "seller"),
		cfg.Field(config.BaseReview, "review_note"),
	}
}

// selectArchiveRows 按"链头"挑待归档的行：只在**本地库判定已通过**的实例里挑，
// 且跳过已归档（幂等）。表里的「人工审核」列**不参与**判断。
//
// 单独抽出来是为了可测：无论表里那一列写成什么，链头说了才算。
func selectArchiveRows(all []existingRow, approved map[string]bool) (out []existingRow, skipped int) {
	for _, r := range all {
		if !approved[r.Code] {
			skipped++
			continue
		}
		if r.Archived {
			continue
		}
		out = append(out, r)
	}
	return out, skipped
}

func RunArchive(opts ArchiveOptions) error {
	cfgPath, dryRun := opts.CfgPath, opts.DryRun
	if cfgPath == "" {
		p, err := config.FindConfigFile()
		if err != nil {
			return err
		}
		cfgPath = p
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
	appToken := cfg.Feishu.Bitable.AppToken
	srcID := cfg.Feishu.Bitable.Tables["submission"]
	dstID := cfg.Feishu.Bitable.Tables["integrated"]
	// 附件**不能跨表复用 file_token**（官方限制），所以归档时要从本地重新上传。
	// ★ 路径从**本地库**读，不读 manifest —— manifest 每次运行被整体重写，
	//   只剩最后一批实例，早先处理的行归档时会"没有图"（这个坑踩过）。
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	if appToken == "" || srcID == "" || dstID == "" {
		return fmt.Errorf("配置缺少 bitable.app_token / tables.submission / tables.integrated")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	if opts.Repair {
		return runRepair(ctx, cfg, client, db, appToken, dstID, dryRun)
	}

	// ★ 2026-10-16 用户拍板（现行口径 §11）：归档的**开关读链头**。
	//
	// 原来用表格筛选「人工审核=通过 且 已归档≠true」。那一列是**人的判断**，跟
	// "审批到底通没通过"是两件事：审批还在审批中，人先在表里勾一下「通过」，
	// 这行就会被搬进「报销整合」—— 与已定口径「归档由审批状态驱动」直接矛盾。
	// 现在只看本地库：`submission.status == 已通过`（= 审批真的通过了，这也是
	// FinalizeApproved 挂的那条链）。表里那两列退化成幂等标记与取值来源。
	approvedWord := store.StateWord("APPROVED")
	approved := map[string]bool{}
	insts, err := db.SyncInstances(ctx, 0)
	if err != nil {
		return fmt.Errorf("读本地库失败: %w", err)
	}
	for _, inst := range insts {
		if statusWord(inst.Sub.Status) == approvedWord {
			approved[inst.Sub.InstanceCode] = true
		}
	}
	all, err := existingRows(ctx, cfg, client, appToken, srcID)
	if err != nil {
		return fmt.Errorf("读取核对表失败: %w", err)
	}
	recs, skippedUnapproved := selectArchiveRows(all, approved)
	if skippedUnapproved > 0 {
		fmt.Printf("（%d 行所在实例在本地库里不是「已通过」→ 跳过，不看表里的「人工审核」）\n",
			skippedUnapproved)
	}

	// ★ 前置去重：先看看整合表里是否已经有这个源行。
	//
	// 为什么需要：正常路径靠源表的「已归档」复选框做幂等，但**若"复制成功、
	// 回写标记失败"（实测发生过一次，因字段不存在），下次就会重复归档**。
	// 这里以整合表的「来源行」为第二道闸，即使标记失败也不会产生重复。
	archived := map[string]bool{}
	if dst, err := client.SearchBitableRecords(ctx, appToken, dstID, nil, 500); err == nil {
		for _, r := range dst {
			if s := fieldText2(r.Fields[cfg.Field(config.BaseReview, "source_row")]); s != "" {
				archived[s] = true
			}
		}
	}
	fmt.Printf("待归档 %d 条（源表 %s → 整合表 %s）\n", len(recs), srcID, dstID)
	if len(recs) == 0 {
		fmt.Println("\n没有待归档的行（只归档本地库判定「已通过」的实例）。")
		return nil
	}
	if dryRun {
		fmt.Println("（dry-run：不写入）")
	}

	var ok, failed, noAttach, dup int
	for _, r := range recs {
		if archived[r.RecordID] {
			dup++
			fmt.Printf("  = %s 整合表已有该行，跳过（防重复归档）\n", r.RecordID)
			// 顺手把标记补上，让源表状态与事实一致
			if !dryRun {
				_ = client.UpdateBitableRecord(ctx, appToken, srcID, r.RecordID,
					map[string]any{cfg.Field(config.BaseReview, "archived"): true})
			}
			continue
		}
		fields := map[string]any{}
		// 重新上传三张图（跨表不能复用 file_token）
		inst := textOfField(r.Fields[cfg.Field(config.BaseReview, "instance_no")])
		if dryRun {
			fmt.Printf("  [dry-run] %s 不真传附件\n", short(inst))
		} else if inst != "" {
			up := uploadImages(ctx, cfg, client, db, appToken, inst, fields)
			// 本地/磁盘都没有、但核对表格子里有的图（表单兜底塞进去的）→ 从源行转存
			up += copyMissingAttachmentsFromRow(ctx, cfg, client, srcID, appToken, r.Fields, fields)
			if up == 0 {
				noAttach++
			}
		}
		for _, k := range carryFields(cfg) {
			v, exists := r.Fields[k]
			if !exists || len(v) == 0 || string(v) == "null" {
				continue
			}
			fields[k] = writable(v)
		}
		fields[cfg.Field(config.BaseReview, "source_row")] = r.RecordID
		fields[cfg.Field(config.BaseReview, "archive_time")] = time.Now().UnixMilli()

		if dryRun {
			b, _ := json.Marshal(fields)
			fmt.Printf("  → %s  %s\n", r.RecordID, string(b))
			ok++
			continue
		}

		if _, err := client.CreateBitableRecord(ctx, appToken, dstID, fields); err != nil {
			failed++
			fmt.Printf("  ✗ %s 复制失败: %v\n", r.RecordID, err)
			continue
		}
		// 复制成功后才标记 —— 保证"标记了 = 确实归档过"
		archFields := map[string]any{
			cfg.Field(config.BaseReview, "archived"):    true,
			cfg.Field(config.BaseReview, "review_time"): time.Now().UnixMilli(),
		}
		err = client.UpdateBitableRecord(ctx, appToken, srcID, r.RecordID, archFields)
		if err == nil {
			noteServiceWriteFields(ctx, db, cfg, r.RecordID,
				textOfField(r.Fields[cfg.Field(config.BaseReview, "instance_no")]), archFields)
		}
		if err != nil {
			fmt.Printf("  ⚠ %s 已复制但标记失败（下次会重复归档，需人工核对）: %v\n", r.RecordID, err)
		}
		ok++
		fmt.Printf("  ✓ %s 已归档\n", r.RecordID)
	}
	fmt.Printf("\n完成：归档 %d，跳过(已存在) %d，失败 %d\n", ok, dup, failed)
	if noAttach > 0 {
		fmt.Printf("注意：%d 条没有带上图片（本地文件已清理或未跑过 extract）—— 图仍可在源表查看。\n", noAttach)
	}
	return nil
}

// uploadImages 把某实例的三张图上传到目标表，填进 fields 的附件字段。
//
// 路径来源有**两级**（这是修"归档没图"的关键）：
//  1. 本地库 evidence.local_png —— 新数据都有；
//  2. **扫 data/extract/files/<实例号>/ 目录** —— 兜底。
//     迁移之前入库的行 local_png 是空的，但图还在磁盘上，
//     按文件名前缀（invoice-/order-/payment-）能还原槽位。
func uploadImages(ctx context.Context, cfg *config.Config, c *feishu.Client, db *store.DB,
	appToken, instanceCode string, fields map[string]any) int {

	var imgs []localImg
	seen := map[string]bool{}
	add := func(im localImg) {
		// 按**磁盘文件名**判重：evidence 的 local_png 与目录扫描指向同一份文件，
		// 不判重会把同一张图传两遍。
		key := im.slot + "|" + filepath.Base(im.path)
		if seen[key] {
			return
		}
		seen[key] = true
		imgs = append(imgs, im)
	}
	if m, err := db.LocalImages(ctx, instanceCode); err == nil {
		for slot, list := range m {
			for _, x := range list {
				add(localImg{slot, x.Filename, x.PNG})
			}
		}
	}
	// ★ 2026-11-26：磁盘兜底**总是**跑（以前只在本地区一张图都没有时才跑）。
	//   原因：被判「重复」的单/票**不进 evidence**（sha 已存在），但图还在磁盘上；
	//   只信证据会让归档缺发票/订单截图（实测 8139B906）。
	for _, im := range scanLocalImages(instanceCode) {
		add(im)
	}

	up := 0
	for _, im := range imgs {
		b, err := readLocalFile(im.path)
		if err != nil {
			continue
		}
		tok, err := c.UploadMedia(ctx, appToken, "bitable_image", im.filename, b)
		if err != nil {
			continue
		}
		prev, _ := fields[im.slot].([]map[string]string)
		fields[im.slot] = append(prev, map[string]string{"file_token": tok})
		up++
	}

	// ★ 付款记录的第二条来源：本地证据里没有付款图时，从**流水侧**补
	//   （见 ledgerpay.go；用户 2026-10-16 口径）。
	//   否则"S 从流水侧补进核对表"的那张图，归档副本里又会缺一次
	//   （本地 evidence 里没有它，uploadImages 自然传不出来 —— 实测 EA990239）。
	payHdr := cfg.Field(config.BaseReview, "payment_att")
	if cfg != nil && payHdr != "" {
		if _, has := fields[payHdr]; !has {
			if insts, err := db.SyncInstanceOne(ctx, instanceCode); err == nil && len(insts) > 0 {
				if srcs := findLedgerPay(ctx, cfg, c, db, PayQueryOf(insts[0].Sub)); len(srcs) > 0 {
					if toks := copyLedgerPayments(ctx, c, cfg.Table(config.BaseFlow, "ledger"),
						appToken, srcs); len(toks) > 0 {
						fields[payHdr] = toks
						up += len(toks)
						fmt.Printf("  ⊕ 归档：付款记录从流水侧补 %d 张（%s）\n", len(toks), srcs[0].Why)
					}
				}
			}
		}
	}
	return up
}

// 文件名前缀 → 审批表单里的槽位名
var slotByPrefix = map[string]string{
	"invoice": "发票",
	"order":   "订单截图",
	"payment": "付款记录",
}

// scanLocalImages 扫 data/extract/files/<实例号>/ 还原三张图。
// 用于 local_png 为空的历史数据。
// 注意：返回的 path 必须与 evidence.local_png 的约定一致 ——
// **相对 data/extract**（如 files/<实例号>/invoice-1-1.png），
// 因为 readLocalFile 会自己拼 data/extract 前缀。
// （曾经返回含前缀的路径，导致又被拼一次，读文件失败。）
func scanLocalImages(instanceCode string) []localImg {
	dir := filepath.Join("data/extract", "files", instanceCode)
	rel := filepath.Join("files", instanceCode)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []localImg
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		base := strings.ToLower(name)
		slot := ""
		for prefix, s := range slotByPrefix {
			if strings.HasPrefix(base, prefix) {
				slot = s
				break
			}
		}
		if slot == "" {
			continue
		}
		out = append(out, localImg{slot, name, filepath.Join(rel, name)})
	}
	return out
}

// localImg 是一张待上传的本地图。
type localImg struct {
	slot     string
	filename string
	path     string
}

// ArchiveOptions 配置一次归档运行。
type ArchiveOptions struct {
	CfgPath string
	DryRun  bool
	// Repair: 补历史 —— 扫描整合表里**没有附件**的行，从本地把图补传上去。
	// 用于修"归档时没转图"的遗留数据（迁移 0003 之前归档的行）。
	Repair bool
}

func readLocalFile(p string) ([]byte, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join("data/extract", p)
	}
	return os.ReadFile(p)
}

// textOfField 兼容"纯字符串"与"富文本片段数组"两种返回形态。
func textOfField(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var segs []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &segs) == nil && len(segs) > 0 {
		var sb strings.Builder
		for _, x := range segs {
			sb.WriteString(x.Text)
		}
		return sb.String()
	}
	return ""
}

func fieldText2(raw json.RawMessage) string { return textOfField(raw) }

// boolCell 读「复选框」单元格：飞书给的是 JSON true/false。
// 空值/缺列/其他形态一律当 false（"没勾"），不要因为读不出来就当成已归档。
func boolCell(raw json.RawMessage) bool {
	var b bool
	if len(raw) > 0 && json.Unmarshal(raw, &b) == nil {
		return b
	}
	return false
}

// runRepair 给整合表里缺附件的行补传图片。
//
// 为什么会有"缺附件"的行：归档时本地路径取不到（manifest 被覆盖 + local_png 是后加的列），
// 于是复制了字段但没传图。图其实还在磁盘上，本函数把它们补回去。
// copyMissingAttachmentsFromRow 把源（报销核对）行附件格**本地没有的图**转存进要写的字段：
// 取临时链接 → 下载 → 重新上传（跨表不能复用 file_token）。
//
// 为什么需要（2026-11-26）：有些图只存在核对表的格子里、本地没有文件 ——
// 典型是"表单兜底"塞进来的订单截图/发票（被判重复的单根本不进 evidence）。
// 只按本地文件归档，整合表就会缺这几张图（实测 8139B906）。
// missingAttachmentSlots 返回这些附件格里**没有图**的格子（纯函数，便于回归测试）。
func missingAttachmentSlots(fields map[string]json.RawMessage, slots []string) []string {
	var out []string
	for _, k := range slots {
		if k == "" {
			continue
		}
		if len(attachmentTokens(fields[k])) == 0 {
			out = append(out, k)
		}
	}
	return out
}

// hasAttachments 判断"待写字段"里这一格是不是已经有附件（字段值是 []map[string]string）。
func hasAttachments(v any) bool {
	switch x := v.(type) {
	case []map[string]string:
		return len(x) > 0
	case []any:
		return len(x) > 0
	}
	return false
}

func copyMissingAttachmentsFromRow(ctx context.Context, cfg *config.Config, c *feishu.Client,
	srcTableID, dstAppToken string, srcFields map[string]json.RawMessage, fields map[string]any) int {
	up := 0
	for _, slot := range []string{
		cfg.Field(config.BaseReview, "invoice_att"),
		cfg.Field(config.BaseReview, "order_att"),
		cfg.Field(config.BaseReview, "payment_att"),
	} {
		if slot == "" || hasAttachments(fields[slot]) {
			continue // 这一格本地已经传上去了
		}
		atts, err := feishu.ParseAttachmentCell(srcFields[slot])
		if err != nil || len(atts) == 0 {
			continue
		}
		var toks []map[string]string
		for i, a := range atts {
			tmp := strings.TrimSpace(a.URL)
			if tmp == "" && a.FileToken != "" {
				urls, err := c.BatchGetTmpDownloadURL(ctx, []string{a.FileToken},
					feishu.BitablePermExtra(srcTableID, 0, nil))
				if err == nil && len(urls) > 0 {
					tmp = urls[0].TmpDownloadURL
				}
			}
			if tmp == "" {
				continue
			}
			var buf bytes.Buffer
			if _, err := c.DownloadTmpURL(ctx, tmp, &buf); err != nil {
				continue
			}
			name := strings.TrimSpace(a.Name)
			if name == "" {
				name = fmt.Sprintf("附件-%d", i+1)
			}
			tok, err := c.UploadMedia(ctx, dstAppToken, "bitable_image", name, buf.Bytes())
			if err != nil {
				continue
			}
			toks = append(toks, map[string]string{"file_token": tok})
		}
		if len(toks) > 0 {
			fields[slot] = toks
			up += len(toks)
		}
	}
	return up
}

func runRepair(ctx context.Context, cfg *config.Config, c *feishu.Client, db *store.DB,
	appToken, dstID string, dryRun bool) error {

	recs, err := c.SearchBitableRecords(ctx, appToken, dstID, nil, 500)
	if err != nil {
		return err
	}
	srcID := cfg.Table(config.BaseReview, "review")
	slots := []string{
		cfg.Field(config.BaseReview, "invoice_att"),
		cfg.Field(config.BaseReview, "order_att"),
		cfg.Field(config.BaseReview, "payment_att"),
	}
	srcRowHdr := cfg.Field(config.BaseReview, "source_row")
	fmt.Printf("扫描整合表 %d 行，找缺附件的\n", len(recs))

	fixed, skipped, failed := 0, 0, 0
	for _, r := range recs {
		inst := textOfField(r.Fields[cfg.Field(config.BaseReview, "instance_no")])
		if inst == "" {
			continue
		}
		// ★ 2026-11-26：按**每一格**判断（以前"只要有一张图就跳过"，
		//   于是"发票/订单截图缺失、只有付款记录"的行永远补不上 —— 实测 8139B906）。
		missing := missingAttachmentSlots(r.Fields, slots)
		if len(missing) == 0 {
			skipped++
			continue
		}
		if dryRun {
			fmt.Printf("  将补图: %s（缺 %v）\n", short(inst), missing)
			fixed++
			continue
		}
		tmp := map[string]any{}
		up := uploadImages(ctx, cfg, c, db, appToken, inst, tmp)
		// 本地没有文件、但源行（报销核对）格子里有图的 → 从源行转存
		if src := textOfField(r.Fields[srcRowHdr]); src != "" && srcID != "" {
			if rec, err := c.GetBitableRecord(ctx, appToken, srcID, src); err == nil {
				up += copyMissingAttachmentsFromRow(ctx, cfg, c, srcID, appToken, rec.Fields, tmp)
			}
		}
		upd := map[string]any{}
		for _, k := range missing {
			if v, ok := tmp[k]; ok && hasAttachments(v) {
				upd[k] = v
			}
		}
		if len(upd) == 0 {
			fmt.Printf("  ⚠ %s 本地与源行都找不到这几格图，跳过: %v\n", short(inst), missing)
			continue
		}
		if err := c.UpdateBitableRecord(ctx, appToken, dstID, r.RecordID, upd); err != nil {
			failed++
			fmt.Printf("  ✗ %s 更新失败: %v\n", short(inst), err)
			continue
		}
		fixed++
		fmt.Printf("  ✓ %s 已补 %d 格 / %d 张图\n", short(inst), len(upd), up)
	}
	fmt.Printf("\n完成：补图 %d 行，跳过（附件齐全）%d 行，失败 %d 行\n", fixed, skipped, failed)
	return nil
}
