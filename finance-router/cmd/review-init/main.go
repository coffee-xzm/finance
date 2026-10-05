// Command review-init 把「报销核对」/「报销整合」两张表的字段补齐到
// internal/bitable.{ReviewTable,IntegratedTable} 的口径。
//
// 什么时候需要：表结构加列了（例如 2026-10-05 用户要求新增「关联采购审批号」），
// 而线上表里还没有这一列 —— 没有列，落表就会报 1254045 FieldNameNotFound，
// 或者被静默丢弃（我们踩过：字段不存在 → "复制成功、回写标记失败"）。
//
// ★ **只新建缺失的列，绝不做类型对齐** —— 线上有人把「发起人」改成了人员字段
// （我们的 schema 也已同步），自动 align 有风险，改类型一律人工在 UI 里做。
//
// 用法：
//
//	go run ./cmd/review-init                 # 只打印计划（默认 dry-run）
//	go run ./cmd/review-init -dry-run=false  # 真建列
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/coffee/finance-router/internal/bitable"
	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
)

func main() {
	cfgPath := flag.String("config", "", "config.yml 路径")
	appToken := flag.String("app-token", "", "默认取 bases.review.app_token")
	dryRun := flag.Bool("dry-run", true, "只打印计划；要真写请 -dry-run=false")
	sleepMS := flag.Int("sleep", 1500, "每次写字段之间的间隔（毫秒）——飞书字段接口连发会 403")
	retry := flag.Int("retry", 4, "单个字段被拒时的最大尝试次数（指数退避）")
	flag.Parse()

	p := *cfgPath
	if p == "" {
		f, err := config.FindConfigFile()
		if err != nil {
			die(err)
		}
		p = f
	}
	cfg, err := config.Load(p)
	if err != nil {
		die(err)
	}
	if *appToken == "" {
		if b, ok := cfg.Base(config.BaseReview); ok {
			*appToken = b.AppToken
		}
	}
	if *appToken == "" {
		*appToken = cfg.Feishu.Bitable.AppToken
	}
	if *appToken == "" {
		die(fmt.Errorf("缺少 app_token（配 bases.review.app_token 或用 -app-token）"))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)

	targets := []struct {
		key  string
		name string
		got  func() bitable.Table
	}{
		{"review", "报销核对", bitable.ReviewTable},
		{"integrated", "报销整合", bitable.IntegratedTable},
	}

	failed := 0
	for _, t := range targets {
		tableID := cfg.Table(config.BaseReview, t.key)
		if tableID == "" {
			fmt.Printf("− %s：配置里没有 bases.review.tables.%s，跳过\n", t.name, t.key)
			continue
		}
		existing, err := client.ListBitableFields(ctx, *appToken, tableID)
		if err != nil {
			die(fmt.Errorf("读 %s（%s）字段失败: %w", t.name, tableID, err))
		}
		byName := map[string]bool{}
		for _, f := range existing {
			byName[f.FieldName] = true
		}
		fmt.Printf("\n== %s（%s）：线上 %d 列，契约 %d 列\n", t.name, tableID, len(existing), len(t.got().Fields))
		for _, tf := range t.got().Fields {
			if byName[tf.Name] {
				continue
			}
			fmt.Printf("   新建  %s  type=%s\n", tf.Name, typeName(tf.Type))
			if *dryRun {
				continue
			}
			if err := retryWrite(*retry, *sleepMS, func() error {
				_, e := client.CreateBitableField(ctx, *appToken, tableID, toSpec(tf))
				return e
			}); err != nil {
				failed++
				fmt.Printf("   ✗ 新建失败: %v\n", err)
				continue
			}
			time.Sleep(time.Duration(*sleepMS) * time.Millisecond)
		}
	}

	if *dryRun {
		fmt.Println("\n（dry-run：没有写入。要真写：-dry-run=false）")
		return
	}
	if failed > 0 {
		fmt.Printf("\n✗ 完成，但有 %d 个字段失败（多为频率限制，重跑本命令会继续补）\n", failed)
		os.Exit(1)
	}
	fmt.Println("\n✓ 完成")
}

func retryWrite(max, sleepMS int, fn func() error) error {
	var err error
	for i := 0; i < max; i++ {
		if err = fn(); err == nil {
			return nil
		}
		if strings.Contains(err.Error(), "DataNotChange") || strings.Contains(err.Error(), "1254606") {
			return nil
		}
		if !(strings.Contains(err.Error(), "91403") || strings.Contains(err.Error(), "Forbidden") ||
			strings.Contains(err.Error(), "1254291")) {
			return err
		}
		d := time.Duration(sleepMS*(i+1)) * time.Millisecond
		fmt.Printf("   … 被限流/拒绝，等待 %v 后重试（%d/%d）\n", d, i+1, max)
		time.Sleep(d)
	}
	return err
}

func toSpec(f bitable.Field) feishu.FieldSpec {
	spec := feishu.FieldSpec{FieldName: f.Name, Type: int(f.Type)}
	var prop map[string]any
	if len(f.Options) > 0 {
		opts := make([]map[string]any, 0, len(f.Options))
		for _, o := range f.Options {
			opts = append(opts, map[string]any{"name": o})
		}
		prop = map[string]any{"options": opts}
	}
	if f.Formatter != "" || f.DateFmt != "" {
		if prop == nil {
			prop = map[string]any{}
		}
		if f.Formatter != "" {
			prop["formatter"] = f.Formatter
		}
		if f.DateFmt != "" {
			prop["date_formatter"] = f.DateFmt
		}
	}
	spec.Property = prop
	return spec
}

func typeName(t bitable.FieldType) string {
	switch t {
	case bitable.TypeText:
		return "文本"
	case bitable.TypeNumber:
		return "数字"
	case bitable.TypeSingleSelect:
		return "单选"
	case bitable.TypeMultiSelect:
		return "多选"
	case bitable.TypeDate:
		return "日期"
	case bitable.TypeCheckbox:
		return "复选框"
	case bitable.TypeURL:
		return "超链接"
	case bitable.TypeUser:
		return "人员"
	case bitable.TypeAttachment:
		return "附件"
	}
	return fmt.Sprintf("type %d", int(t))
}

func die(err error) {
	fmt.Fprintf(os.Stderr, "\n✗ %v\n", err)
	os.Exit(1)
}
