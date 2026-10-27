// imgrepair.go —— 修"附件名字/类型跟内容不符"的坏图。
//
// 2026-10-27 用户口径：「他们在发票整合表中的图片不一样，但部分图损坏，需要修复」。
//
// 查下来不是字节坏了，而是**飞书按文件名后缀判类型**，而我们的名字和内容常对不上：
//
//	60 张 发票：内容是 PNG（OCR 要图片，所以把 PDF 转成 300dpi PNG），名字还叫「xxx.pdf」
//	            → 飞书当 PDF 打开一个 PNG → 表里点开就是"文件已损坏"；
//	22 张 付款记录：名字叫「付款截图-<code>-1」（没后缀）→ 存成 .bin/octet-stream → 预览白屏；
//	 4 张 名字 .png、内容 JPEG。
//
// 修法：把这几张图**按正确后缀重新上传**（字节不动，只改名字/类型），再替换单元格里的
// file_token。上传侧已经改在 feishu.UploadMedia（见 internal/feishu/media.go），所以新数据
// 不会再错；这个任务是补历史。
package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
	"github.com/coffee/finance-router/internal/store"
)

// ImageNameFix 是一张"名字/类型与内容不符"的附件。
type ImageNameFix struct {
	Table    string // review / integrated
	RecordID string
	Instance string
	Field    string // 发票 / 订单截图 / 付款记录
	Name     string // 现在的名字
	Fixed    string // 修好后的名字
	Declared string // 飞书现在存的类型
	Real     string // 真实类型（按字节头）
	Token    string
}

// imageSlots 是要体检的三个槽位（顺序固定，便于日志对照）。
var imageSlots = [][2]string{
	{"invoice_att", "发票"},
	{"order_att", "订单截图"},
	{"payment_att", "付款记录"},
}

// needsRename 判断这张附件要不要修：真实类型认得出来，且名字后缀或飞书类型跟它不符。
func needsRename(name, declaredType string, data []byte) (string, string, bool) {
	kind, ok := feishu.SniffMedia(data)
	if !ok {
		return "", "", false // 认不出内容 → 不动（可能是别的格式，别瞎改）
	}
	fixed, _ := feishu.NormalizeMediaName(name, data)
	extBad := !strings.EqualFold(path.Ext(name), kind.Ext) &&
		!(kind.Ext == ".jpg" && strings.EqualFold(path.Ext(name), ".jpeg"))
	typeBad := !strings.HasPrefix(strings.ToLower(declaredType), "image/") &&
		!strings.EqualFold(declaredType, kind.MIMEType)
	if !extBad && !typeBad && fixed == name {
		return fixed, kind.Ext, false
	}
	return fixed, kind.Ext, extBad || typeBad || fixed != name
}

// RepairImageNames 扫描「报销核对 + 报销整合」两张表，把类型/后缀不符的附件重新上传并回写。
//
// instance 非空时只修这个实例的行；dryRun 只打印不动手。
func RepairImageNames(cfgPath, instance string, dryRun bool) error {
	cfg, err := loadCfgOrFind(cfgPath)
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.Paths.DB)
	if err != nil {
		return fmt.Errorf("打开本地库失败: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	rb, ok := cfg.Base(config.BaseReview)
	if !ok || rb.AppToken == "" {
		return fmt.Errorf("配置缺少 review base")
	}
	appToken := rb.AppToken
	R := func(k string) string { return cfg.Field(config.BaseReview, k) }

	stats := map[string]int{}
	var fixes []ImageNameFix
	for _, tableKey := range []string{"review", "integrated"} {
		tbl := cfg.Table(config.BaseReview, tableKey)
		if tbl == "" {
			continue
		}
		recs, err := client.SearchBitableRecordsAll(ctx, appToken, tbl, feishu.SearchOptions{PageSize: 500})
		if err != nil {
			return fmt.Errorf("读 %s: %w", tableKey, err)
		}
		stats[tableKey+"_rows"] = len(recs)
		for _, r := range recs {
			code := textOfField(r.Fields[R("instance_no")])
			if code == "" || (instance != "" && !strings.HasPrefix(code, instance)) {
				continue
			}
			fields := map[string]any{}
			for _, s := range imageSlots {
				hdr := R(s[0])
				atts, _ := feishu.ParseAttachmentCell(r.Fields[hdr])
				if len(atts) == 0 {
					continue
				}
				out := make([]map[string]string, 0, len(atts))
				changed := false
				for i, a := range atts {
					stats["attachments"]++
					urls, uerr := client.BatchGetTmpDownloadURL(ctx, []string{a.FileToken}, "")
					var u string
					if uerr == nil && len(urls) > 0 {
						u = urls[0].TmpDownloadURL
					}
					if u == "" {
						u = a.TmpURL
					}
					var buf bytes.Buffer
					if _, derr := client.DownloadTmpURL(ctx, u, &buf); derr != nil {
						fmt.Printf("  ⚠ %s %s #%d 下载失败（跳过）: %v\n", short(code), s[1], i+1, derr)
						out = append(out, map[string]string{"file_token": a.FileToken})
						continue
					}
					fixedName, real, need := needsRename(a.Name, a.Type, buf.Bytes())
					if !need {
						out = append(out, map[string]string{"file_token": a.FileToken})
						continue
					}
					fixes = append(fixes, ImageNameFix{
						Table: tableKey, RecordID: r.RecordID, Instance: code, Field: s[1],
						Name: a.Name, Fixed: fixedName, Declared: a.Type, Real: real, Token: a.FileToken,
					})
					stats["bad"]++
					if dryRun {
						out = append(out, map[string]string{"file_token": a.FileToken})
						continue
					}
					tok, uerr2 := client.UploadMedia(ctx, appToken, "bitable_image", fixedName, buf.Bytes())
					if uerr2 != nil {
						fmt.Printf("  ✗ %s %s #%d 重新上传失败: %v\n", short(code), s[1], i+1, uerr2)
						out = append(out, map[string]string{"file_token": a.FileToken})
						continue
					}
					out = append(out, map[string]string{"file_token": tok})
					changed = true
					stats["fixed"]++
					fmt.Printf("  ✓ %s %s #%d %s → %s\n", short(code), s[1], i+1, a.Name, fixedName)
				}
				if changed {
					fields[hdr] = out
				}
			}
			if len(fields) == 0 {
				continue
			}
			if err := client.UpdateBitableRecord(ctx, appToken, tbl, r.RecordID, fields); err != nil {
				fmt.Printf("  ✗ %s %s 回写失败: %v\n", tableKey, short(code), err)
				continue
			}
			// 服务写表 → 进同一条哈希链（否则下次对账会误报"人工改动"）。
			noteServiceWriteFields(ctx, db, cfg, r.RecordID, code, fields)
			stats["records_updated"]++
		}
	}

	// 按"错法"汇总，便于人一眼看出根源。
	pattern := map[string]int{}
	for _, f := range fixes {
		pattern[fmt.Sprintf("%s → %s（飞书存成 %s）", path.Ext(f.Name), f.Real, orDash(f.Declared))]++
	}
	keys := make([]string, 0, len(pattern))
	for k := range pattern {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return pattern[keys[i]] > pattern[keys[j]] })

	fmt.Printf("\n扫描：核对表 %d 行 / 整合表 %d 行，附件 %d 个\n",
		stats["review_rows"], stats["integrated_rows"], stats["attachments"])
	fmt.Printf("名字/类型与内容不符：%d 个\n", stats["bad"])
	for _, k := range keys {
		fmt.Printf("  %-38s %d 张\n", k, pattern[k])
	}
	if dryRun {
		fmt.Printf("（dry-run：没上传、没改表。要真修：加 -task-apply）\n")
		return nil
	}
	fmt.Printf("已修复 %d 张，涉及 %d 行记录\n", stats["fixed"], stats["records_updated"])
	return nil
}
