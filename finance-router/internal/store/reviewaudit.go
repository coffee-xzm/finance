// reviewaudit.go（store 侧）—— 「报销核对」行的**链**与**快照**。
//
// 口径（用户 2026-10-16）：
//
//	· 服务写入与人工修改都进同一条 **哈希链**（`audit_log`：append-only + prev_hash/row_hash）；
//	· 每条链记录带该行的**全量版本**（detail 里 `version`）→ 最终状态代表表格状态、可复原；
//	· `review_snapshot` 只是链头的物化缓存（可从链重建），用来做"逐行 diff"和报告；
//	· **默认不回写表格**。
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// 链上跟「报销核对」行有关的三种动作。
const (
	// ChainReviewBootstrap：第一次观测到这一行（还没有基线）——不写这条，
	// 首次对账会把整行报成"人工改动"。
	ChainReviewBootstrap = "review_bootstrap"
	// ChainReviewService：服务自己写表（sync / archive / notify / reviewflow）。
	ChainReviewService = "service_write"
	// ChainReviewHuman：对账发现表里跟我们记的不一样 → 人在多维表格里改了。
	ChainReviewHuman = "human_edit"
)

// ChainReviewEntity 是链记录的 entity 名（区分 submission 那套老记录）。
const ChainReviewEntity = "review_row"

// 链上还可以有**说明**记录：不针对某一行，只为把"哪些历史记录是误判/当时的取舍"
// 写进这条不可改的链，供后人读历史时不被误导（2026-10-16 用户口径：宁可追加说明，
// 也不改写历史）。它同样参与哈希链，同样 append-only。
const (
	ChainAuditNote   = "audit_note"
	ChainAuditEntity = "audit"
)

// AppendAuditNote 追加一条说明记录（entity=audit，entity_id 留空）。
func (d *DB) AppendAuditNote(ctx context.Context, actor, detail string) (int64, error) {
	if strings.TrimSpace(detail) == "" {
		return 0, fmt.Errorf("说明内容不能为空")
	}
	return d.appendChain(ctx, actor, ChainAuditEntity, "", ChainAuditNote, detail)
}

// ChainEntriesByAction 按 action 读链记录（最新的在前，limit<=0 时默认 50）。
// 说明记录（audit_note）与某行的历史都用它读。
func (d *DB) ChainEntriesByAction(ctx context.Context, action string, limit int) ([]ChainEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.sql.QueryContext(ctx, `
		SELECT id, at, actor, entity_id, action, detail, row_hash, prev_hash
		FROM audit_log WHERE action = ? ORDER BY id DESC LIMIT ?`, action, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainEntry
	for rows.Next() {
		var e ChainEntry
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.EntityID, &e.Action, &e.Detail,
			&e.RowHash, &e.PrevHash); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReviewSnapshot 是一行「报销核对」的链头（物化缓存）。
type ReviewSnapshot struct {
	RecordID     string
	InstanceCode string
	VersionHash  string
	FieldsJSON   string
	ChainID      int64
	SeenAt       string
}

// ChainEntry 是一条链记录。
type ChainEntry struct {
	ID       int64
	At       string
	Actor    string
	EntityID string
	Action   string
	Detail   string
	RowHash  string
	PrevHash string
}

// appendChain 追加一条链记录（通用版：actor / entity / detail 都可指定）。
// 它是**唯一**往 audit_log 写入的出口 —— 哈希链只有一处计算，才不会算歪。
func (d *DB) appendChain(ctx context.Context, actor, entity, entityID, action, detail string) (int64, error) {
	var prev string
	_ = d.sql.QueryRowContext(ctx,
		`SELECT row_hash FROM audit_log ORDER BY id DESC LIMIT 1`).Scan(&prev)
	at := now()
	row := fmt.Sprintf("%s|%s|%s|%s|%s", at, entityID, action, detail, prev)
	res, err := d.sql.ExecContext(ctx, `
		INSERT INTO audit_log(at, actor, entity, entity_id, action, detail, row_hash, prev_hash)
		VALUES (?,?,?,?,?,?,?,?)`,
		at, actor, entity, entityID, action, detail, sha256Hex(row), prev)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AppendReviewChain 追加一条「报销核对」行的链记录，返回 chain id。
//
// detail 的约定（调用方按此拼）：{"changed":[…],"version":{…},"note":"…"}。
func (d *DB) AppendReviewChain(ctx context.Context, actor, recordID, action, detail string) (int64, error) {
	if recordID == "" {
		return 0, fmt.Errorf("record_id 不能为空")
	}
	return d.appendChain(ctx, actor, ChainReviewEntity, recordID, action, detail)
}

// ReviewSnapshotOf 读某行的链头（没有返回 ok=false）。
func (d *DB) ReviewSnapshotOf(ctx context.Context, recordID string) (ReviewSnapshot, bool, error) {
	var s ReviewSnapshot
	err := d.sql.QueryRowContext(ctx, `
		SELECT record_id, instance_code, version_hash, fields_json, chain_id, seen_at
		FROM review_snapshot WHERE record_id = ?`, recordID).
		Scan(&s.RecordID, &s.InstanceCode, &s.VersionHash, &s.FieldsJSON, &s.ChainID, &s.SeenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	return s, true, nil
}

// UpsertReviewSnapshot 覆盖写链头。
func (d *DB) UpsertReviewSnapshot(ctx context.Context, s ReviewSnapshot) error {
	if s.RecordID == "" {
		return fmt.Errorf("record_id 不能为空")
	}
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO review_snapshot(record_id, instance_code, version_hash, fields_json, chain_id, seen_at)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(record_id) DO UPDATE SET
			instance_code=excluded.instance_code, version_hash=excluded.version_hash,
			fields_json=excluded.fields_json, chain_id=excluded.chain_id, seen_at=excluded.seen_at`,
		s.RecordID, s.InstanceCode, s.VersionHash, s.FieldsJSON, s.ChainID, now())
	return err
}

// ReviewSnapshots 列出链头（可按实例过滤；instance 为空 = 全部）。
func (d *DB) ReviewSnapshots(ctx context.Context, instance string, limit int) ([]ReviewSnapshot, error) {
	if limit <= 0 {
		limit = 1000
	}
	q := `SELECT record_id, instance_code, version_hash, fields_json, chain_id, seen_at
	      FROM review_snapshot`
	args := []any{}
	if instance != "" {
		q += ` WHERE instance_code = ?`
		args = append(args, instance)
	}
	q += ` ORDER BY seen_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewSnapshot
	for rows.Next() {
		var s ReviewSnapshot
		if err := rows.Scan(&s.RecordID, &s.InstanceCode, &s.VersionHash, &s.FieldsJSON,
			&s.ChainID, &s.SeenAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ReviewChainHistory 读某行的链历史（按时间正序）；action 为空 = 全部。
func (d *DB) ReviewChainHistory(ctx context.Context, recordID, action string, limit int) ([]ChainEntry, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT id, at, actor, entity_id, action, detail, row_hash, prev_hash
	      FROM audit_log WHERE entity = ? AND entity_id = ?`
	args := []any{ChainReviewEntity, recordID}
	if action != "" {
		q += ` AND action = ?`
		args = append(args, action)
	}
	q += ` ORDER BY id LIMIT ?`
	args = append(args, limit)
	rows, err := d.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainEntry
	for rows.Next() {
		var e ChainEntry
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.EntityID, &e.Action, &e.Detail,
			&e.RowHash, &e.PrevHash); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ChainBreak 描述哈希链在哪一条断开。
type ChainBreak struct {
	ID       int64
	At       string
	Action   string
	Reason   string
	WantHash string
	GotHash  string
}

// isChainSeed 判断一条审计是不是"链起点"（不是哈希，而是迁移里塞的标记）。
//
// 历史原因：migrations/0011 直接 INSERT 了一条 `row_hash='migration-0011'` 的
// 配置改名记录（它不是哈希，也没法回溯算）。这种行必须当成**链起点**接受，
// 否则每条真实库一验就是"断链"，告警就没人看了。
func isChainSeed(rowHash string) bool {
	if len(rowHash) != 64 {
		return true
	}
	for _, r := range rowHash {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return true
		}
	}
	return false
}

// VerifyChain 从头重算整条 audit_log 的哈希链。
//
// 断链 = 库里有人**直接改过**（app 层改不了：触发器禁止 UPDATE/DELETE，
// 但把 db 文件拷出来改再拷回去是能绕过的 —— 这正是要抓的）。
// 迁移塞的"链起点"行（见 isChainSeed）不算断链。
// 返回 (总条数, 第一处断裂)。
func (d *DB) VerifyChain(ctx context.Context) (int, *ChainBreak, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, at, entity_id, action, detail, row_hash, prev_hash
		 FROM audit_log ORDER BY id`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	prev := ""
	n := 0
	for rows.Next() {
		var id int64
		var at, entityID, action, detail, rowHash, prevHash string
		if err := rows.Scan(&id, &at, &entityID, &action, &detail, &rowHash, &prevHash); err != nil {
			return n, nil, err
		}
		n++
		if isChainSeed(rowHash) {
			prev = rowHash // 链起点：接受它，后面的记录接在它上面
			continue
		}
		want := sha256Hex(fmt.Sprintf("%s|%s|%s|%s|%s", at, entityID, action, detail, prev))
		if prevHash != prev || rowHash != want {
			return n, &ChainBreak{
				ID: id, At: at, Action: action,
				Reason:   "prev_hash 或 row_hash 对不上（库被外部改过）",
				WantHash: want, GotHash: rowHash,
			}, nil
		}
		prev = rowHash
	}
	return n, nil, rows.Err()
}

// ReviewFieldChange 是链记录里的一处字段改动。
type ReviewFieldChange struct {
	Field string `json:"field"`
	Old   string `json:"old,omitempty"`
	New   string `json:"new,omitempty"`
}

// ReviewChainDetail 是链记录 detail 的解析结果。
type ReviewChainDetail struct {
	Changed []ReviewFieldChange        `json:"changed"`
	Version map[string]json.RawMessage `json:"version"`
	Note    string                     `json:"note,omitempty"`
}

// DeleteReviewSnapshots 删掉若干行的链头缓存。
//
// 行被剔掉（拒绝/撤回 → PurgeInstance）时必须一起删：否则那一行以后被重建时，
// 旧链头会让首次对账把整行误报成"人工改动"。
func (d *DB) DeleteReviewSnapshots(ctx context.Context, recordIDs []string) (int64, error) {
	var n int64
	for _, id := range recordIDs {
		if id == "" {
			continue
		}
		res, err := d.sql.ExecContext(ctx, `DELETE FROM review_snapshot WHERE record_id = ?`, id)
		if err != nil {
			return n, err
		}
		if c, err := res.RowsAffected(); err == nil {
			n += c
		}
	}
	return n, nil
}

// RecentReviewChain 取最近 N 条某种动作的「报销核对」链记录（跨行，倒序）。
func (d *DB) RecentReviewChain(ctx context.Context, action string, limit int) ([]ChainEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	q := `SELECT id, at, actor, entity_id, action, detail, row_hash, prev_hash
	      FROM audit_log WHERE entity = ?`
	args := []any{ChainReviewEntity}
	if action != "" {
		q += ` AND action = ?`
		args = append(args, action)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChainEntry
	for rows.Next() {
		var e ChainEntry
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.EntityID, &e.Action, &e.Detail,
			&e.RowHash, &e.PrevHash); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ParseReviewChainDetail 解析 detail；解析失败返回空结构（不报错：历史记录可能形态不同）。
func ParseReviewChainDetail(detail string) ReviewChainDetail {
	var d ReviewChainDetail
	if detail == "" {
		return d
	}
	_ = json.Unmarshal([]byte(detail), &d)
	return d
}
