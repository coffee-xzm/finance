package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// FlowRegisterSync 是"一张「27-流水登记」登记单"的本地留痕（表见 migrations/0009）。
//
// 它是这一步的幂等锚点：事件重放时看 state 是否已 applied，是就跳过；
// 也是"全部明细登记完成后才开票"的判据。
type FlowRegisterSync struct {
	InstanceCode         string
	PurchaseInstanceCode string
	LedgerRecordID       string
	ItemIndex            int
	State                string // awaiting_applicant / applied / failed / blocked / rejected
	LastError            string
	CreatedAt            string
	UpdatedAt            string
}

// 登记单状态。
const (
	FlowRegisterAwaiting = "awaiting_applicant" // 已代建并退回给登记人
	FlowRegisterApplied  = "applied"            // 数据已覆盖到流水行
	FlowRegisterFailed   = "failed"             // 建单就没成功（可重试）
	// FlowRegisterBlocked 表示"单建出来了、但退不回给登记人"（例如审批节点配成
	// 「自动通过」，没有待办任务可回退）——这是**定义侧的问题**，自动重试只会
	// 每 10 分钟多建一张作废单，所以只等人改完定义后手动补跑。
	FlowRegisterBlocked = "blocked"
	// FlowRegisterRejected 表示这张登记单**被审批人拒绝**：流水行已删除、
	// 采购表已标记「个人垫付」（见 pipeline.RejectFlowRegister）。
	// 这是终态：补漏扫描不应再重放它。
	FlowRegisterRejected = "rejected"
)

// UpsertFlowRegister 写入/更新一张登记单的留痕。
func (d *DB) UpsertFlowRegister(ctx context.Context, r FlowRegisterSync) error {
	now := time.Now().Format(time.RFC3339)
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO flow_register (
			instance_code, purchase_instance_code, ledger_record_id, item_index,
			state, last_error, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(instance_code) DO UPDATE SET
			purchase_instance_code=excluded.purchase_instance_code,
			ledger_record_id=excluded.ledger_record_id,
			-- ★ 2026-11-23：序号**永远不许被 0 覆盖**。
			--   以前调用方漏传 ItemIndex（如"登记 applied"那次 upsert）会把已有序号刷成 0，
			--   "一明细一发票单"的判据（item_index>0）从此不成立 → 登记完成后一张发票单都不建。
			item_index=CASE WHEN excluded.item_index > 0 THEN excluded.item_index ELSE item_index END,
			state=excluded.state,
			last_error=excluded.last_error,
			updated_at=excluded.updated_at`,
		r.InstanceCode, r.PurchaseInstanceCode, r.LedgerRecordID, r.ItemIndex,
		r.State, r.LastError, r.CreatedAt, r.UpdatedAt)
	return err
}

// GetFlowRegister 取一张登记单留痕；不存在返回 (nil,false,nil)。
func (d *DB) GetFlowRegister(ctx context.Context, instanceCode string) (*FlowRegisterSync, bool, error) {
	var r FlowRegisterSync
	err := d.sql.QueryRowContext(ctx, `
		SELECT instance_code, purchase_instance_code, ledger_record_id, item_index,
		       state, last_error, created_at, updated_at
		  FROM flow_register WHERE instance_code = ?`, instanceCode).
		Scan(&r.InstanceCode, &r.PurchaseInstanceCode, &r.LedgerRecordID, &r.ItemIndex,
			&r.State, &r.LastError, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &r, true, nil
}

// SetFlowRegisterState 只更新状态与失败原因。
func (d *DB) SetFlowRegisterState(ctx context.Context, instanceCode, state, lastErr string) error {
	_, err := d.sql.ExecContext(ctx,
		`UPDATE flow_register SET state=?, last_error=?, updated_at=? WHERE instance_code=?`,
		state, lastErr, time.Now().Format(time.RFC3339), instanceCode)
	return err
}

// MarkFlowRegisterRejected 把一张登记单标成"被拒已清理"：状态置 rejected，
// 并**清空 ledger_record_id**（那一行已经被删掉了，再指着它就是死引用）。
//
// 用 UPSERT：notify 模式/人工发的登记单本地可能没有留痕，也要能记上，
// 否则补漏扫描每轮都会重放一次（虽然幂等，但会刷日志）。
func (d *DB) MarkFlowRegisterRejected(ctx context.Context, instanceCode, note string) error {
	now := time.Now().Format(time.RFC3339)
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO flow_register (instance_code, state, last_error, ledger_record_id,
			purchase_instance_code, item_index, created_at, updated_at)
		VALUES (?,?,?,'','',0,?,?)
		ON CONFLICT(instance_code) DO UPDATE SET
			state=excluded.state, last_error=excluded.last_error,
			ledger_record_id='', updated_at=excluded.updated_at`,
		instanceCode, FlowRegisterRejected, note, now, now)
	return err
}

// DeleteFlowRegister 丢掉一张登记单的留痕（用于"上一张没退回去、换 uuid 重建"）。
func (d *DB) DeleteFlowRegister(ctx context.Context, instanceCode string) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM flow_register WHERE instance_code = ?`, instanceCode)
	return err
}

// KnownLedgerRecordIDs 返回"本服务写过的收支表行"的 record_id 集合，
// 值是一句来源说明（purchase:<采购实例> / register:<登记单实例>）。
//
// 为什么需要：收支表里还有**人手工加的行**（历史导入、手工补记），它们没有
// 本地留痕。一次性脚本 `cmd/invoice-backfill` 用这个差集判断"哪些行是本服务
// 没管过的"，再给它们补开「27发票收集」。
//
// 口径：purchase_sync.ledger_record_ids（JSON 数组）+ flow_register.ledger_record_id。
func (d *DB) KnownLedgerRecordIDs(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	rows, err := d.sql.QueryContext(ctx,
		`SELECT purchase_instance_code, ledger_record_ids FROM purchase_sync
		  WHERE ledger_record_ids <> ''`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var code, ids string
		if err := rows.Scan(&code, &ids); err != nil {
			rows.Close()
			return out, err
		}
		for _, id := range parseList(ids) {
			if id != "" {
				out[id] = "purchase:" + code
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	rows2, err := d.sql.QueryContext(ctx,
		`SELECT instance_code, ledger_record_id FROM flow_register WHERE ledger_record_id <> ''`)
	if err != nil {
		return out, err
	}
	defer rows2.Close()
	for rows2.Next() {
		var code, id string
		if err := rows2.Scan(&code, &id); err != nil {
			return out, err
		}
		if _, exists := out[id]; !exists {
			out[id] = "register:" + code
		}
	}
	return out, rows2.Err()
}

// FlowRegistersOfPurchase 取某采购带出的全部登记单（按明细序号）。
func (d *DB) FlowRegistersOfPurchase(ctx context.Context, purchaseInstanceCode string) ([]FlowRegisterSync, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT instance_code, purchase_instance_code, ledger_record_id, item_index,
		       state, last_error, created_at, updated_at
		  FROM flow_register WHERE purchase_instance_code = ? ORDER BY item_index`, purchaseInstanceCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FlowRegisterSync
	for rows.Next() {
		var r FlowRegisterSync
		if err := rows.Scan(&r.InstanceCode, &r.PurchaseInstanceCode, &r.LedgerRecordID, &r.ItemIndex,
			&r.State, &r.LastError, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
