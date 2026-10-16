// reviewaudit.go —— 「报销核对」行的**留痕与对账**（只记录，不回写）。
//
// 用户口径（2026-10-16）：
//  1. 人工修改也进哈希链（服务写入与人工改动同一条链）；
//  2. 每条链记录带该行的**全量版本** → 最终状态代表表格状态、且可复原；
//  3. **默认不回写表格**（对账只告警）。要复原只能人手跑 `-task rebuild-review`。
//
// 为什么"全量版本"而不是只存字段 diff：可复原 + 可时间旅行都要求链本身能算出状态；
// 直接取"该行最后一条链记录"就是当前状态，不必写重放逻辑。
//
// 规范化（关键）：飞书附件单元格里带 `url`/`tmp_url`（每次读都不一样，24h 过期），
// 直接拿原始 JSON 算哈希会"每次都变"→ 每次对账都误报人工改动。
// 所以附件只保留 `file_token`+`name`，并按 file_token 排序；其余字段按 key 排序后序列化。
package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// FieldChange 是一个字段的改动。
type FieldChange struct {
	Field string
	Old   string
	New   string
}

// NormalizeReviewFields 把一行「报销核对」的字段值规范化成可比较、可复原的形态。
//
//   - 附件数组 → [{"file_token":…,"name":…}]（丢 url/tmp_url，按 token 排序）；
//   - 对象 → key 排序（json.Marshal 对 map 天然有序）；
//   - 数字 → 原样（JSON 数字）；空值/null 统一丢掉。
func NormalizeReviewFields(fields map[string]json.RawMessage) map[string]any {
	out := map[string]any{}
	for k, raw := range fields {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			out[k] = string(raw) // 解析不了就按原文留着（可比较）
			continue
		}
		nv, empty := normalizeValue(v)
		if empty {
			continue
		}
		out[k] = nv
	}
	return out
}

// normalizeValue 递归规范化；第二个返回值表示"这一项算空"。
func normalizeValue(v any) (any, bool) {
	// ★ 链接/文本单元格的三种形态是**同一个值**，必须先折平，否则每次读都可能变一次：
	//
	//	[{"text":"202609230001","type":"text"}]                       ← 我们写普通字符串后读到的
	//	{"link":"http://202609230001","text":"202609230001","type":"url"} ← 飞书把它当 URL 存之后读到的
	//	"202609230001"
	//
	// 实测 2026-10-16：服务写一次「关联采购审批号」之后，飞书把这一格从"文本片段数组"
	// 变成"URL 对象"，下一次对账就把它当成**人工改动**记进了链（10 行假警报）。
	// 现在统一只比较**文本**（link 丢掉）—— 这几列人看的就是文本；代价是"只改链接不改文本"
	// 这一类改动不会被发现（记录在现行口径 §10）。
	if txt, ok := linkOrTextValue(v); ok {
		return txt, strings.TrimSpace(txt) == ""
	}
	switch t := v.(type) {
	case nil:
		return nil, true
	case string:
		return t, strings.TrimSpace(t) == ""
	case float64, bool:
		return t, false
	case []any:
		if len(t) == 0 {
			return nil, true
		}
		// 附件数组：元素带 file_token
		isAttach := true
		for _, e := range t {
			m, ok := e.(map[string]any)
			if !ok {
				isAttach = false
				break
			}
			if _, ok := m["file_token"]; !ok {
				isAttach = false
				break
			}
		}
		if isAttach {
			type att struct {
				Token string `json:"file_token"`
				Name  string `json:"name"`
			}
			atts := make([]att, 0, len(t))
			for _, e := range t {
				m := e.(map[string]any)
				tok, _ := m["file_token"].(string)
				if tok == "" {
					continue
				}
				name, _ := m["name"].(string)
				atts = append(atts, att{Token: tok, Name: name})
			}
			if len(atts) == 0 {
				return nil, true
			}
			sort.Slice(atts, func(i, j int) bool { return atts[i].Token < atts[j].Token })
			return atts, false
		}
		// 富文本 / 人员 / 链接等：逐项规范化，丢掉全空项
		items := make([]any, 0, len(t))
		for _, e := range t {
			nv, empty := normalizeValue(e)
			if empty {
				continue
			}
			items = append(items, nv)
		}
		if len(items) == 0 {
			return nil, true
		}
		return items, false
	case map[string]any:
		// 链接字段：{link,text} —— link 是稳定的，留着；纯空对象算空
		sub := map[string]any{}
		for k, e := range t {
			if k == "url" || k == "tmp_url" {
				continue // 签名直链：每次读都变，且会过期
			}
			nv, empty := normalizeValue(e)
			if empty {
				continue
			}
			sub[k] = nv
		}
		if len(sub) == 0 {
			return nil, true
		}
		return sub, false
	}
	return v, false
}

// NormalizeParsedFields 把一份**已经反序列化**的字段表再过一遍当前规范化规则。
//
// 为什么需要：`review_snapshot` 里存的是"当年的规范化结果"，而规则会演进
// （2026-10-16 把链接/文本的三种形态折成文本）。比较前两边都过一遍**当前**规则，
// 规则升级就只表现为"哈希变了但字段没变" → 只刷新快照、不写链（自愈），
// 而不是凭空造出一堆"人工改动"。
func NormalizeParsedFields(fields map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range fields {
		nv, empty := normalizeValue(v)
		if empty {
			continue
		}
		out[k] = nv
	}
	return out
}

// linkOrTextValue 认"链接/富文本"这一族值，返回它的**文本**：
//
//	{"link":…,"text":…,"type":…}  → text（没有 text 就用 link）
//	[{"text":…,"type":"text"}, …] → 各段文本拼起来
//
// 只认"只带 link/text/type 这几个键"的对象 —— 人员字段（id/name）、附件（file_token）、
// 多选（纯字符串）都不算，交回原来的分支处理。
func linkOrTextValue(v any) (string, bool) {
	switch t := v.(type) {
	case map[string]any:
		for k := range t {
			switch k {
			case "link", "text", "type":
			default:
				return "", false
			}
		}
		txt, _ := t["text"].(string)
		if strings.TrimSpace(txt) == "" {
			txt, _ = t["link"].(string)
		}
		return txt, true
	case []any:
		if len(t) == 0 {
			return "", false
		}
		var sb strings.Builder
		for _, e := range t {
			txt, ok := linkOrTextValue(e)
			if !ok {
				return "", false
			}
			sb.WriteString(txt)
		}
		return sb.String(), true
	}
	return "", false
}

// CanonicalJSON 把规范化后的字段序列化成稳定字符串（key 有序）。
func CanonicalJSON(fields map[string]any) string {
	b, err := json.Marshal(fields) // encoding/json 对 map 的 key 排序 → 稳定
	if err != nil {
		return ""
	}
	return string(b)
}

// FieldsHash 是规范化字段的哈希（对账先比它，不同再逐字段 diff）。
func FieldsHash(fields map[string]any) string {
	sum := sha256.Sum256([]byte(CanonicalJSON(fields)))
	return hex.EncodeToString(sum[:])
}

// ParseCanonicalFields 把快照里的 fields_json 读回来。
func ParseCanonicalFields(s string) map[string]any {
	out := map[string]any{}
	if s == "" {
		return out
	}
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

// DiffFields 逐字段比对两份规范化字段。
func DiffFields(oldF, newF map[string]any) []FieldChange {
	keys := map[string]bool{}
	for k := range oldF {
		keys[k] = true
	}
	for k := range newF {
		keys[k] = true
	}
	var out []FieldChange
	for k := range keys {
		ob, _ := json.Marshal(oldF[k])
		nb, _ := json.Marshal(newF[k])
		if string(ob) == string(nb) {
			continue
		}
		out = append(out, FieldChange{Field: k, Old: clip(string(ob)), New: clip(string(nb))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

func clip(s string) string {
	r := []rune(s)
	if string(r) == "null" {
		return ""
	}
	if len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return s
}

// ReviewRowObserver 负责"对账一行"：读快照 → diff → 写链 → 更新快照。
type ReviewRowObserver struct {
	DB  *store.DB
	Cfg *config.Config
	// Quiet=true 时只写链/快照，不打印（sync 内部按需打印）
	Quiet bool
}

// Observe 对比"表里现值"与链头，发现差异就写一条 human_edit 链记录。
//
// 返回：是否发现人工改动 + 改动列表（都为空 = 与链头一致）。
// 第一次观测到这一行时写 review_bootstrap（不算人工改动）。
func (o *ReviewRowObserver) Observe(ctx context.Context, recordID, instance string,
	fields map[string]json.RawMessage) ([]FieldChange, error) {

	if o == nil || o.DB == nil || recordID == "" {
		return nil, nil
	}
	cur := NormalizeReviewFields(fields)
	curJSON := CanonicalJSON(cur)
	curHash := FieldsHash(cur)

	snap, ok, err := o.DB.ReviewSnapshotOf(ctx, recordID)
	if err != nil {
		return nil, err
	}
	if !ok {
		// 播种：第一次看到这一行 —— 不写这条，首次对账会把整行报成人工改动
		if _, err := o.note(ctx, "system", recordID, instance, store.ChainReviewBootstrap,
			nil, cur, "首次观测（建立基线）"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if snap.VersionHash == curHash {
		return nil, nil
	}

	changes := DiffFields(NormalizeParsedFields(ParseCanonicalFields(snap.FieldsJSON)), cur)
	if len(changes) == 0 {
		// 哈希不同但字段相同（不该发生）→ 只刷新快照，不写链
		return nil, o.DB.UpsertReviewSnapshot(ctx, store.ReviewSnapshot{
			RecordID: recordID, InstanceCode: instance, VersionHash: curHash,
			FieldsJSON: curJSON, ChainID: snap.ChainID,
		})
	}
	if _, err := o.note(ctx, "human", recordID, instance, store.ChainReviewHuman,
		changes, cur, "对账发现：表里与链头不一致（人工/外部改动）"); err != nil {
		return nil, err
	}
	if !o.Quiet {
		for _, c := range changes {
			fmt.Printf("      ⚠ 人工改动 %s %s: %s → %s\n",
				short(instance), c.Field, dash(c.Old), dash(c.New))
		}
	}
	return changes, nil
}

// NoteServiceWrite 记"服务自己刚写了这一行"。
//
// 必须在服务写表成功后调用（sync / archive / notify / reviewflow 四处），
// 否则这些写入会在下一次对账里被误报成人工改动。
func (o *ReviewRowObserver) NoteServiceWrite(ctx context.Context, recordID, instance string,
	written map[string]json.RawMessage) error {

	if o == nil || o.DB == nil || recordID == "" || len(written) == 0 {
		return nil
	}
	snap, ok, err := o.DB.ReviewSnapshotOf(ctx, recordID)
	if err != nil {
		return err
	}
	if !ok {
		// ★ 还没有基线 → **不要**用"我们写的这几列"造一个残缺快照。
		//
		// 实测踩过：新建行时用本次写入的列建了快照，下一次对账读到**整行**，
		// 那些我们没写的列（飞书自己算的/别的路径写的）全被报成"人工改动"。
		// 这里只写链（记录服务动作），基线下一次对账读整行时再建。
		detail, derr := json.Marshal(map[string]any{
			"changed": writtenChanges(written),
			"note":    "服务写入（还没有基线，下一次对账建基线）",
		})
		if derr != nil {
			return derr
		}
		_, err := o.DB.AppendReviewChain(ctx, "system", recordID, store.ChainReviewService, string(detail))
		return err
	}
	base := NormalizeParsedFields(ParseCanonicalFields(snap.FieldsJSON))
	// 把本次写入的字段合并进基线（写 null = 清空 → 删掉这一项）
	for k, raw := range written {
		if len(raw) == 0 || string(raw) == "null" {
			delete(base, k)
			continue
		}
		nv, empty := normalizeValue(anyJSON(raw))
		if empty {
			delete(base, k)
			continue
		}
		base[k] = nv
	}
	_, err = o.note(ctx, "system", recordID, instance, store.ChainReviewService,
		writtenChanges(written), base, "服务写入")
	return err
}

// writtenChanges 把"本次写下去的列"整理成链里的 changed 列表。
func writtenChanges(written map[string]json.RawMessage) []FieldChange {
	var changed []FieldChange
	for k, v := range written {
		changed = append(changed, FieldChange{Field: k, New: clip(string(v))})
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].Field < changed[j].Field })
	return changed
}

// note 拼 detail（changed + 全量 version）→ 写链 → 更新快照。
func (o *ReviewRowObserver) note(ctx context.Context, actor, recordID, instance, action string,
	changes []FieldChange, version map[string]any, note string) (int64, error) {

	detail, err := json.Marshal(map[string]any{
		"changed": changes,
		"version": version,
		"note":    note,
	})
	if err != nil {
		return 0, err
	}
	id, err := o.DB.AppendReviewChain(ctx, actor, recordID, action, string(detail))
	if err != nil {
		return 0, err
	}
	err = o.DB.UpsertReviewSnapshot(ctx, store.ReviewSnapshot{
		RecordID: recordID, InstanceCode: instance,
		VersionHash: FieldsHash(version), FieldsJSON: CanonicalJSON(version), ChainID: id,
	})
	return id, err
}

// anyJSON 把 json.RawMessage 解成 any（解不了就返回原串）。
func anyJSON(raw json.RawMessage) any {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return v
}

func dash(s string) string {
	if s == "" {
		return "（空）"
	}
	return s
}

// ────────────────────────── 三个运维入口 ──────────────────────────

// RunReviewReconcile 是 `serve -task reconcile`：
//  1. 校验整条哈希链（断链 = 库被外部改过）；
//  2. 全表对账：把"表里 ≠ 链头"的改动补记进链，并打印出来（**不回写表格**）；
//  3. 打印最近的人工改动历史。
func RunReviewReconcile(cfgPath, instance string, dryRun bool) error {
	cfg, err := loadCfgOrFind(cfgPath)
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	n, brk, err := db.VerifyChain(ctx)
	if err != nil {
		return err
	}
	if brk != nil {
		fmt.Printf("⛔ 哈希链在 id=%d（%s %s）断开：%s\n", brk.ID, brk.At, brk.Action, brk.Reason)
		fmt.Printf("   期望 %s…，实际 %s…\n", clip(brk.WantHash), clip(brk.GotHash))
	} else {
		fmt.Printf("✓ 哈希链完整（%d 条）\n", n)
	}

	base, _ := cfg.Base(config.BaseReview)
	appToken, tableID := base.AppToken, cfg.Table(config.BaseReview, "review")
	if appToken == "" || tableID == "" {
		return fmt.Errorf("配置缺少核对表 base/table")
	}
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	recs, err := client.SearchBitableRecordsAll(ctx, appToken, tableID,
		feishu.SearchOptions{PageSize: 500})
	if err != nil {
		return fmt.Errorf("读核对表失败: %w", err)
	}
	obs := &ReviewRowObserver{DB: db, Cfg: cfg, Quiet: dryRun}
	F := func(k string) string { return cfg.Field(config.BaseReview, k) }
	total, edited := 0, 0
	for _, r := range recs {
		code := textOfField(r.Fields[F("instance_no")])
		if code == "" {
			continue
		}
		if instance != "" && code != instance {
			continue
		}
		total++
		if dryRun {
			// dry-run：只比哈希，不写链
			cur := NormalizeReviewFields(r.Fields)
			if snap, ok, _ := db.ReviewSnapshotOf(ctx, r.RecordID); ok &&
				snap.VersionHash != FieldsHash(cur) {
				edited++
				for _, c := range DiffFields(ParseCanonicalFields(snap.FieldsJSON), cur) {
					fmt.Printf("  （dry-run）⚠ 待记录 %s %s: %s → %s\n",
						short(code), c.Field, dash(c.Old), dash(c.New))
				}
			}
			continue
		}
		ch, err := obs.Observe(ctx, r.RecordID, code, r.Fields)
		if err != nil {
			fmt.Printf("  ⚠ %s 对账失败: %v\n", short(code), err)
			continue
		}
		if len(ch) > 0 {
			edited++
		}
	}
	fmt.Printf("对账：核对表 %d 行，本次记录人工改动 %d 行（%s）\n",
		total, edited, map[bool]string{true: "dry-run，未写链", false: "已写入哈希链"}[dryRun])

	// 最近的人工改动历史（各取最近 10 条）
	fmt.Println("\n最近的人工改动：")
	ents, err := db.RecentReviewChain(ctx, store.ChainReviewHuman, 10)
	if err != nil {
		return err
	}
	if len(ents) == 0 {
		fmt.Println("  （没有）")
	}
	for _, e := range ents {
		d := store.ParseReviewChainDetail(e.Detail)
		var fields []string
		for i, c := range d.Changed {
			if i >= 3 {
				fields = append(fields, fmt.Sprintf("等 %d 处", len(d.Changed)))
				break
			}
			fields = append(fields, fmt.Sprintf("%s=%s", c.Field, clip(c.New)))
		}
		fmt.Printf("  %s  %s  %s\n", e.At, short(e.EntityID), strings.Join(fields, "，"))
	}

	// 链里的**说明**记录（audit_note）：别人读过上面这张"人工改动"列表后，
	// 需要知道其中哪些其实是误判 —— 说明就在这里补一句。
	if notes, nerr := db.ChainEntriesByAction(ctx, store.ChainAuditNote, 3); nerr == nil {
		for _, n := range notes {
			d := store.ParseReviewChainDetail(n.Detail)
			if d.Note == "" {
				continue
			}
			fmt.Printf("\n链里有说明（%s）：%s\n", n.At, d.Note)
		}
	}
	return nil
}

// FalsePositiveCutoff 是"表示形态误判"修好上线的时刻（2026-10-16 19:42）。
//
// 在此之前的 `human_edit` 都是同一个值的不同 JSON 写法被判成了改动
// （见 reviewaudit.go 的 linkOrTextValue 与 docs/current-rules.md §10）。
const FalsePositiveCutoff = "2026-10-16T19:42:00+08:00"

// AnnotateFalseHumanEdits 是 `serve -task audit-note`：
// 把"规范化 bug 造成的假 human_edit"在链里**追加一条说明**（声明，不改写历史）。
//
// 用追加而不是删除，是因为链的规矩是 append-only：删中间一条会让后面所有行的
// prev_hash 失效，只能重算——那等于改写历史。这里只写一句"这些是误判"，
// 历史照样可复现，读报告的人也不会被误导。
//
// 判据（两条都满足才算误判，避免把真改动也"赦免"）：
//  1. 记录时间早于 FalsePositiveCutoff；
//  2. 每处改动里 Old/New 至少有一边带 JSON 信封（含 "text" 或 "link"）——
//     真的人工改动是"旧值 → 新值"，不会带这种信封。
//
// 幂等：链里已经有覆盖同样 id 集合的说明 → 直接跳过。
func AnnotateFalseHumanEdits(cfgPath string, dryRun bool) error {
	cfg, err := loadCfgOrFind(cfgPath)
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	cutoff, err := time.Parse(time.RFC3339, FalsePositiveCutoff)
	if err != nil {
		return fmt.Errorf("cutoff 解析失败: %w", err)
	}
	ents, err := db.ChainEntriesByAction(ctx, store.ChainReviewHuman, 500)
	if err != nil {
		return fmt.Errorf("读链失败: %w", err)
	}
	var ids []string
	var skipped []string
	for _, e := range ents {
		at, perr := time.Parse(time.RFC3339, e.At)
		if perr != nil || !at.Before(cutoff) {
			continue
		}
		d := store.ParseReviewChainDetail(e.Detail)
		if len(d.Changed) == 0 || !envelopeChanges(d.Changed) {
			skipped = append(skipped, e.EntityID+"（"+e.At+"，看着不像表示形态误判）")
			continue
		}
		ids = append(ids, e.EntityID)
	}
	if len(ids) == 0 {
		fmt.Println("没有需要声明的记录（链里没有 cutoff 之前的表示形态误判）。")
		return nil
	}
	sort.Strings(ids)

	// 幂等：已有说明覆盖了同一批 id → 不再追加
	if notes, nerr := db.ChainEntriesByAction(ctx, store.ChainAuditNote, 20); nerr == nil {
		for _, n := range notes {
			if sameStringSet(falsePositiveIDs(n.Detail), ids) {
				fmt.Printf("链里已经有覆盖这 %d 条的说明（%s），跳过。\n", len(ids), n.At)
				return nil
			}
		}
	}

	note := fmt.Sprintf("对账假警报声明：以下 %d 条 human_edit 是**表示形态误判**（同一个值的 "+
		"\"x\" / [{\"text\":\"x\"}] / {\"link\":…,\"text\":\"x\"} 三种写法被判成了改动），"+
		"不是人改的；规则已在 %s 修好（折平 + 老快照重规范化）。这些记录**保留不改写**（链 append-only），"+
		"仅在此声明。id=%s", len(ids), FalsePositiveCutoff, strings.Join(ids, ","))
	detail, err := json.Marshal(map[string]any{
		"note":               note,
		"reason":             "representation_change_false_positive",
		"false_positive_ids": ids,
		"cutoff":             FalsePositiveCutoff,
	})
	if err != nil {
		return err
	}
	for _, s := range skipped {
		fmt.Printf("  · 未列入（另有 %s\n", s)
	}
	fmt.Printf("将追加说明：%d 条假警报\n%s\n", len(ids), note)
	if dryRun {
		fmt.Println("（dry-run：没写链）")
		return nil
	}
	id, err := db.AppendAuditNote(ctx, "system", string(detail))
	if err != nil {
		return fmt.Errorf("写说明失败: %w", err)
	}
	fmt.Printf("✓ 已追加说明（chain id=%d）\n", id)
	return nil
}

// envelopeChanges 判断这批改动是不是"表示形态"的（Old/New 带 JSON 信封）。
func envelopeChanges(changes []store.ReviewFieldChange) bool {
	for _, c := range changes {
		if !strings.Contains(c.Old, `"text"`) && !strings.Contains(c.Old, `"link"`) &&
			!strings.Contains(c.New, `"text"`) && !strings.Contains(c.New, `"link"`) {
			return false
		}
	}
	return true
}

// falsePositiveIDs 从说明记录里取出它声明的那批 id。
func falsePositiveIDs(detail string) []string {
	var m struct {
		FalsePositiveIDs []string `json:"false_positive_ids"`
	}
	if json.Unmarshal([]byte(detail), &m) != nil {
		return nil
	}
	return m.FalsePositiveIDs
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	x, y := append([]string{}, a...), append([]string{}, b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// RunReviewHistory 是 `serve -task review-history`：打印某行/某实例的版本历史。
func RunReviewHistory(cfgPath, instanceOrRow string, limit int) error {
	cfg, err := loadCfgOrFind(cfgPath)
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if instanceOrRow == "" {
		return fmt.Errorf("review-history 需要 -instance / -row")
	}
	rows := []string{instanceOrRow}
	if !strings.Contains(instanceOrRow, "-") || len(instanceOrRow) < 20 {
		// 看着像实例 code（或前缀）→ 找出它的所有行
		snaps, err := db.ReviewSnapshots(ctx, "", 1000)
		if err != nil {
			return err
		}
		rows = rows[:0]
		for _, s := range snaps {
			if strings.HasPrefix(s.InstanceCode, instanceOrRow) {
				rows = append(rows, s.RecordID)
			}
		}
		if len(rows) == 0 {
			return fmt.Errorf("本地没有 %s 的行（对账还没跑过？）", instanceOrRow)
		}
	}
	for _, rid := range rows {
		ents, err := db.ReviewChainHistory(ctx, rid, "", limit)
		if err != nil {
			return err
		}
		fmt.Printf("=== 行 %s（%d 版）\n", rid, len(ents))
		for i, e := range ents {
			d := store.ParseReviewChainDetail(e.Detail)
			var fields []string
			for _, c := range d.Changed {
				fields = append(fields, c.Field)
			}
			fmt.Printf("  [%d] %s  %-16s %s  %s\n", i+1, e.At, e.Action, e.Actor,
				strings.Join(fields, "，"))
		}
	}
	return nil
}

// RebuildReview 是 `serve -task rebuild-review`：**灾难复原**（默认只打印）。
//
// 把链头版本里"可写列"写回核对表。只读列（公式/查找/自动编号/附件以外的计算列）
// 由飞书自己维护，跳过；`-apply` 才真的写。**平时的 sync 从不回写。**
func RebuildReview(cfgPath, instance string, apply bool) error {
	cfg, err := loadCfgOrFind(cfgPath)
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	snaps, err := db.ReviewSnapshots(ctx, "", 2000)
	if err != nil {
		return err
	}
	if instance != "" {
		// 允许只给实例 code 前缀（跟 review-history 一致，方便手打）
		kept := snaps[:0]
		for _, s := range snaps {
			if strings.HasPrefix(s.InstanceCode, instance) {
				kept = append(kept, s)
			}
		}
		snaps = kept
	}
	if len(snaps) == 0 {
		return fmt.Errorf("本地没有链头（先跑 serve -task reconcile 建基线）")
	}
	base, _ := cfg.Base(config.BaseReview)
	appToken, tableID := base.AppToken, cfg.Table(config.BaseReview, "review")
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	// 可写列：字典里出现过、且不是只读列。先取线上字段清单，按类型过滤。
	fields, err := client.ListBitableFields(ctx, appToken, tableID)
	if err != nil {
		return fmt.Errorf("读字段列表失败: %w", err)
	}
	readonly := map[string]bool{}
	writable := map[string]bool{}
	for _, f := range fields {
		switch f.Type {
		case 19, 20, 21, 1001, 1002, 1003, 1004, 1005: // 公式/查找/自动编号/创建时间等只读
			readonly[f.FieldName] = true
		default:
			writable[f.FieldName] = true
		}
	}
	done := 0
	for _, s := range snaps {
		vers := ParseCanonicalFields(s.FieldsJSON)
		out := map[string]any{}
		for k, v := range vers {
			if readonly[k] || !writable[k] {
				continue
			}
			out[k] = v
		}
		if s.InstanceCode != "" {
			// 附件不能复用 token，但同表内写回 file_token 是允许的（同一张表）
			_ = out
		}
		if !apply {
			fmt.Printf("  （dry-run）%s ← %d 列（链头 %s）\n", s.RecordID, len(out), s.SeenAt)
			done++
			continue
		}
		if err := client.UpdateBitableRecord(ctx, appToken, tableID, s.RecordID, out); err != nil {
			fmt.Printf("  ✗ %s 复原失败: %v\n", s.RecordID, err)
			continue
		}
		done++
		fmt.Printf("  ✓ %s 已按链头复原（%d 列）\n", s.RecordID, len(out))
	}
	fmt.Printf("复原：%d 行（apply=%v）\n", done, apply)
	return nil
}

// loadCfgOrFind 读配置（路径为空就自动找）。
func loadCfgOrFind(cfgPath string) (*config.Config, error) {
	if cfgPath == "" {
		p, err := config.FindConfigFile()
		if err != nil {
			return nil, err
		}
		cfgPath = p
	}
	return config.Load(cfgPath)
}
