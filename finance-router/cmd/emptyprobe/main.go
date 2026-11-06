// Command emptyprobe 只读盘点多维表格各列的空值分布，并按"是不是本服务写的行"分组。
//
// 目的：回答"为什么发票表/流水表有很多空格子" —— 是哪几列空、空的是不是我们写的行。
// **不写任何数据、不改任何字段**（本地库用 mode=ro 打开）。
//
// 用法：
//
//	go run ./cmd/emptyprobe -config config.yml -db <finance.db 副本>
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/coffee/finance-router/internal/config"
	"github.com/coffee/finance-router/internal/feishu"
)

type target struct {
	key  string
	desc string
	base string
	tbl  string
	attr string // ledger / review / none
}

func main() {
	cfgPath := flag.String("config", "", "配置文件路径（默认自动查找）")
	only := flag.String("table", "", "只看一张：ledger / review / integrated / request")
	sample := flag.Int("sample", 2, "每个空列打印几条样本 record_id")
	dbPath := flag.String("db", "", "本地库副本（只读），用于区分服务写的行")
	cols := flag.String("cols", "", "列名，逗号分隔：只导出这些列的逐行取值（配合 -table）")
	values := flag.String("values", "", "列名，逗号分隔：打印这些列的非空取值分布")
	flag.Parse()

	p := *cfgPath
	if p == "" {
		found, err := config.FindConfigFile()
		if err != nil {
			fmt.Printf("✗ 找不到配置: %v\n", err)
			os.Exit(1)
		}
		p = found
	}
	cfg, err := config.Load(p)
	if err != nil {
		fmt.Printf("✗ 读配置失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("配置: %s\n", p)

	var svcLedger, svcReview map[string]bool
	if *dbPath != "" {
		svcLedger, svcReview, err = loadAttribution(*dbPath)
		if err != nil {
			fmt.Printf("✗ 读本地库失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("本地库: %s（服务写过 流水行 %d、核对表行 %d）\n", *dbPath, len(svcLedger), len(svcReview))
	}
	fmt.Println()

	client := feishu.NewClient(cfg.Feishu.BaseURL, cfg.Feishu.AppID, cfg.Feishu.AppSecret)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	targets := []target{
		{"ledger", "收支表", config.BaseFlow, cfg.Table(config.BaseFlow, "ledger"), "ledger"},
		{"review", "报销核对", config.BaseReview, cfg.Table(config.BaseReview, "review"), "review"},
		{"integrated", "报销整合", config.BaseReview, cfg.Table(config.BaseReview, "integrated"), "review"},
		{"request", "采购申请表", "purchase_request", cfg.Table("purchase_request", "request"), "none"},
	}
	for _, t := range targets {
		if *only != "" && *only != t.key {
			continue
		}
		if t.tbl == "" {
			continue
		}
		base, ok := cfg.Base(t.base)
		if !ok || base.AppToken == "" {
			continue
		}
		var svc map[string]bool
		switch t.attr {
		case "ledger":
			svc = svcLedger
		case "review":
			svc = svcReview
		}
		if err := inspect(ctx, client, t, base.AppToken, *sample, svc); err != nil {
			fmt.Printf("✗ %s: %v\n\n", t.desc, err)
		}
		if *cols != "" || *values != "" {
			if err := detail(ctx, client, t, base.AppToken, splitCols(*cols), splitCols(*values)); err != nil {
				fmt.Printf("✗ 明细 %s: %v\n\n", t.desc, err)
			}
		}
	}
}

// loadAttribution 从本地库读出"本服务写过哪些表行"（只读打开）。
func loadAttribution(path string) (ledger, review map[string]bool, err error) {
	db, err := sql.Open("sqlite", path+"?mode=ro&_pragma=query_only(1)")
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	ledger, review = map[string]bool{}, map[string]bool{}
	rows, err := db.Query(`SELECT ledger_record_ids FROM purchase_sync WHERE ledger_record_ids <> ''`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return nil, nil, err
		}
		addJSONList(ledger, s)
	}
	rows.Close()

	rows2, err := db.Query(`SELECT ledger_record_id FROM flow_register WHERE ledger_record_id <> ''`)
	if err != nil {
		return nil, nil, err
	}
	for rows2.Next() {
		var s string
		if err := rows2.Scan(&s); err != nil {
			rows2.Close()
			return nil, nil, err
		}
		if s != "" {
			ledger[s] = true
		}
	}
	rows2.Close()

	rows3, err := db.Query(`SELECT review_record_ids FROM submission WHERE review_record_ids <> ''`)
	if err != nil {
		return nil, nil, err
	}
	for rows3.Next() {
		var s string
		if err := rows3.Scan(&s); err != nil {
			rows3.Close()
			return nil, nil, err
		}
		addJSONList(review, s)
	}
	rows3.Close()
	return ledger, review, nil
}

func addJSONList(m map[string]bool, s string) {
	var xs []string
	if err := json.Unmarshal([]byte(s), &xs); err != nil {
		return
	}
	for _, x := range xs {
		if x != "" {
			m[x] = true
		}
	}
}

type stat struct {
	name     string
	uiType   string
	emptyAll int
	emptySvc int
	svcTotal int
	allTotal int
	samples  []string
	shapes   map[string]int
}

func inspect(ctx context.Context, c *feishu.Client, t target, appToken string, sample int,
	svcSet map[string]bool) error {

	fmt.Printf("================ %s（%s）================\n", t.desc, t.tbl)
	fields, err := c.ListBitableFields(ctx, appToken, t.tbl)
	if err != nil {
		return fmt.Errorf("读字段失败: %w", err)
	}
	recs, err := c.SearchBitableRecordsAll(ctx, appToken, t.tbl, feishu.SearchOptions{PageSize: 500})
	if err != nil {
		return fmt.Errorf("读记录失败: %w", err)
	}

	stats := make([]*stat, 0, len(fields))
	for _, f := range fields {
		stats = append(stats, &stat{name: f.FieldName, uiType: f.UIType, shapes: map[string]int{}})
	}

	svcTotal, otherTotal := 0, 0
	for _, r := range recs {
		isSvc := svcSet != nil && svcSet[r.RecordID]
		if isSvc {
			svcTotal++
		} else if svcSet != nil {
			otherTotal++
		}
		for _, s := range stats {
			s.allTotal++
			raw, ok := r.Fields[s.name]
			empty := !ok || isEmpty(raw)
			if isSvc {
				s.svcTotal++
				if empty {
					s.emptySvc++
				}
			}
			if empty {
				s.emptyAll++
				if len(s.samples) < sample {
					s.samples = append(s.samples, r.RecordID)
				}
			} else if k := shape(raw); len(s.shapes) < 200 {
				s.shapes[k]++
			}
		}
	}

	scope := fmt.Sprintf("记录 %d 条", len(recs))
	if svcSet != nil {
		scope += fmt.Sprintf("（服务写 %d / 其它 %d）", svcTotal, otherTotal)
	}
	fmt.Printf("字段 %d 个，%s\n\n", len(fields), scope)

	sort.SliceStable(stats, func(i, j int) bool { return stats[i].emptyAll > stats[j].emptyAll })

	if svcSet != nil {
		fmt.Printf("%-26s %-12s %-12s %-16s %s\n", "列名", "类型", "总空率", "服务写的行空率", "非空取值形态")
	} else {
		fmt.Printf("%-26s %-12s %-12s %s\n", "列名", "类型", "总空率", "非空取值形态")
	}
	fmt.Println(strings.Repeat("-", 104))
	for _, s := range stats {
		if s.emptyAll == 0 {
			continue
		}
		pctAll := pct(s.emptyAll, s.allTotal)
		shapes := topShapes(s.shapes, 2)
		if svcSet != nil {
			fmt.Printf("%-26s %-12s %3d/%-3d %5.1f%%  %3d/%-3d %5.1f%%  %s\n",
				trunc(s.name, 24), trunc(s.uiType, 10),
				s.emptyAll, s.allTotal, pctAll,
				s.emptySvc, s.svcTotal, pct(s.emptySvc, s.svcTotal), shapes)
		} else {
			fmt.Printf("%-26s %-12s %3d/%-3d %5.1f%%  %s\n",
				trunc(s.name, 24), trunc(s.uiType, 10), s.emptyAll, s.allTotal, pctAll, shapes)
		}
		if len(s.samples) > 0 {
			fmt.Printf("    空样本: %s\n", strings.Join(s.samples, " "))
		}
	}
	fmt.Println()
	return nil
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) * 100 / float64(b)
}

func topShapes(m map[string]int, n int) string {
	type kv struct {
		k string
		v int
	}
	var xs []kv
	for k, v := range m {
		xs = append(xs, kv{k, v})
	}
	sort.Slice(xs, func(i, j int) bool {
		if xs[i].v != xs[j].v {
			return xs[i].v > xs[j].v
		}
		return xs[i].k < xs[j].k
	})
	var out []string
	for i, x := range xs {
		if i >= n {
			break
		}
		out = append(out, fmt.Sprintf("%s×%d", x.k, x.v))
	}
	return strings.Join(out, "，")
}

func isEmpty(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return true
	}
	return emptyValue(v)
}

func emptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	case bool, float64:
		return false
	case []any:
		if len(x) == 0 {
			return true
		}
		for _, e := range x {
			if !emptyValue(e) {
				return false
			}
		}
		return true
	case map[string]any:
		if t, ok := x["text"]; ok {
			if s, ok := t.(string); ok && strings.TrimSpace(s) != "" {
				return false
			}
		}
		if l, ok := x["link"]; ok {
			if s, ok := l.(string); ok && strings.TrimSpace(s) != "" {
				return false
			}
		}
		if len(x) == 0 {
			return true
		}
		for k, e := range x {
			if k == "text" || k == "link" {
				continue
			}
			if !emptyValue(e) {
				return false
			}
		}
		return true
	}
	return false
}

func shape(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "?"
	}
	switch x := v.(type) {
	case string:
		return "字符串"
	case bool:
		return "布尔"
	case float64:
		return "数字"
	case []any:
		if len(x) == 0 {
			return "空数组"
		}
		if m, ok := x[0].(map[string]any); ok {
			for _, k := range []string{"file_token", "link", "text", "id", "open_id", "name", "value"} {
				if _, ok := m[k]; ok {
					if s, ok := m[k].(string); ok && k == "value" {
						return "选项(" + trunc(s, 8) + ")"
					}
					return "数组[" + k + "]"
				}
			}
			return "数组[对象]"
		}
		return fmt.Sprintf("数组[%d项]", len(x))
	case map[string]any:
		return "对象"
	}
	return "?"
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func splitCols(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// detail 打印逐行取值（-cols）与列取值分布（-values）。
func detail(ctx context.Context, c *feishu.Client, t target, appToken string,
	cols, values []string) error {
	recs, err := c.SearchBitableRecordsAll(ctx, appToken, t.tbl, feishu.SearchOptions{PageSize: 500})
	if err != nil {
		return err
	}
	if len(cols) > 0 {
		fmt.Printf("---- %s 逐行（%d 行）----\n", t.desc, len(recs))
		fmt.Println(strings.Join(append([]string{"record_id"}, cols...), "\t"))
		for _, r := range recs {
			cells := []string{r.RecordID}
			for _, col := range cols {
				cells = append(cells, cellText(r.Fields[col]))
			}
			fmt.Println(strings.Join(cells, "\t"))
		}
		fmt.Println()
	}
	for _, col := range values {
		cnt := map[string]int{}
		for _, r := range recs {
			cnt[cellText(r.Fields[col])]++
		}
		type kv struct {
			k string
			v int
		}
		var xs []kv
		for k, v := range cnt {
			xs = append(xs, kv{k, v})
		}
		sort.Slice(xs, func(i, j int) bool {
			if xs[i].v != xs[j].v {
				return xs[i].v > xs[j].v
			}
			return xs[i].k < xs[j].k
		})
		fmt.Printf("---- %s「%s」取值分布 ----\n", t.desc, col)
		for i, x := range xs {
			if i >= 25 {
				fmt.Printf("  …（还有 %d 种）\n", len(xs)-i)
				break
			}
			fmt.Printf("  %-40s %d\n", x.k, x.v)
		}
		fmt.Println()
	}
	return nil
}

// cellText 把单元格压成一行短文本，便于看表。
func cellText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "∅"
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "?"
	}
	if emptyValue(v) {
		return "∅"
	}
	s := flatten(v)
	return trunc(strings.ReplaceAll(s, "\n", " "), 40)
}

func flatten(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return fmt.Sprint(x)
	case float64:
		return fmt.Sprintf("%g", x)
	case []any:
		var parts []string
		for _, e := range x {
			parts = append(parts, flatten(e))
		}
		return strings.Join(parts, ",")
	case map[string]any:
		for _, k := range []string{"text", "name", "value", "file_token", "link", "id"} {
			if raw, ok := x[k]; ok {
				if s := flatten(raw); s != "" {
					return s
				}
			}
		}
		var parts []string
		for k, e := range x {
			parts = append(parts, k+"="+flatten(e))
		}
		sort.Strings(parts)
		return strings.Join(parts, " ")
	}
	return "?"
}
