package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// PurchaseSync 是"一条采购审批被本服务处理过"的本地记录（表见 migrations/0007）。
//
// 它是采购链路的幂等锚点：事件重放时看它是否已有 invoice_instance_code / ledger_record_ids，
// 有就跳过对应动作。
type PurchaseSync struct {
	PurchaseInstanceCode string
	ApprovalCode         string
	ApplicantUserID      string
	PurchaseStatus       string
	ProjectGroup         string
	MirrorRecordID       string
	LedgerRecordIDs      []string
	RequestRecordIDs     []string // 写进 wiki「27采购申请表」的行 id
	FlowRegisterCodes    []string // 为每条明细代建的「27-流水登记」实例 code（与 LedgerRecordIDs 同序）
	InvoiceInstanceCode  string
	DraftState           string
	LastError            string
	CreatedAt            string
	UpdatedAt            string
}

// GetPurchase 取一条采购处理记录；不存在返回 (nil,false,nil)。
func (d *DB) GetPurchase(ctx context.Context, instanceCode string) (*PurchaseSync, bool, error) {
	var p PurchaseSync
	var ledger, request, flowReg string
	err := d.sql.QueryRowContext(ctx, `
		SELECT purchase_instance_code, approval_code, applicant_user_id, purchase_status,
		       project_group, mirror_record_id, ledger_record_ids, request_record_ids,
		       flow_register_codes, invoice_instance_code, draft_state, last_error, created_at, updated_at
		  FROM purchase_sync WHERE purchase_instance_code = ?`, instanceCode).
		Scan(&p.PurchaseInstanceCode, &p.ApprovalCode, &p.ApplicantUserID, &p.PurchaseStatus,
			&p.ProjectGroup, &p.MirrorRecordID, &ledger, &request, &flowReg, &p.InvoiceInstanceCode,
			&p.DraftState, &p.LastError, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if ledger != "" {
		_ = json.Unmarshal([]byte(ledger), &p.LedgerRecordIDs)
	}
	if request != "" {
		_ = json.Unmarshal([]byte(request), &p.RequestRecordIDs)
	}
	if flowReg != "" {
		_ = json.Unmarshal([]byte(flowReg), &p.FlowRegisterCodes)
	}
	return &p, true, nil
}

// AllPurchases 取全部采购处理记录（按创建时间升序）。回填/对账用。
func (d *DB) AllPurchases(ctx context.Context) ([]PurchaseSync, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT purchase_instance_code, approval_code, applicant_user_id, purchase_status,
		       project_group, mirror_record_id, ledger_record_ids, request_record_ids,
		       flow_register_codes, invoice_instance_code, draft_state, last_error, created_at, updated_at
		  FROM purchase_sync ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PurchaseSync
	for rows.Next() {
		var p PurchaseSync
		var ledger, request, flowReg string
		if err := rows.Scan(&p.PurchaseInstanceCode, &p.ApprovalCode, &p.ApplicantUserID,
			&p.PurchaseStatus, &p.ProjectGroup, &p.MirrorRecordID, &ledger, &request, &flowReg,
			&p.InvoiceInstanceCode, &p.DraftState, &p.LastError, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		if ledger != "" {
			_ = json.Unmarshal([]byte(ledger), &p.LedgerRecordIDs)
		}
		if request != "" {
			_ = json.Unmarshal([]byte(request), &p.RequestRecordIDs)
		}
		if flowReg != "" {
			_ = json.Unmarshal([]byte(flowReg), &p.FlowRegisterCodes)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertPurchase 写入/更新一条采购处理记录。
func (d *DB) UpsertPurchase(ctx context.Context, p PurchaseSync) error {
	now := time.Now().Format(time.RFC3339)
	if p.CreatedAt == "" {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	ledger, _ := json.Marshal(p.LedgerRecordIDs)
	request, _ := json.Marshal(p.RequestRecordIDs)
	flowReg, _ := json.Marshal(p.FlowRegisterCodes)
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO purchase_sync (
			purchase_instance_code, approval_code, applicant_user_id, purchase_status,
			project_group, mirror_record_id, ledger_record_ids, request_record_ids,
			flow_register_codes, invoice_instance_code, draft_state, last_error, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(purchase_instance_code) DO UPDATE SET
			approval_code=excluded.approval_code,
			applicant_user_id=excluded.applicant_user_id,
			purchase_status=excluded.purchase_status,
			project_group=excluded.project_group,
			mirror_record_id=excluded.mirror_record_id,
			ledger_record_ids=excluded.ledger_record_ids,
			request_record_ids=excluded.request_record_ids,
			flow_register_codes=excluded.flow_register_codes,
			invoice_instance_code=excluded.invoice_instance_code,
			draft_state=excluded.draft_state,
			last_error=excluded.last_error,
			updated_at=excluded.updated_at`,
		p.PurchaseInstanceCode, p.ApprovalCode, p.ApplicantUserID, p.PurchaseStatus,
		p.ProjectGroup, p.MirrorRecordID, string(ledger), string(request), string(flowReg),
		p.InvoiceInstanceCode, p.DraftState, p.LastError, p.CreatedAt, p.UpdatedAt)
	return err
}

// SetPurchaseDraft 只更新代建/退回状态（失败原因可空）。
func (d *DB) SetPurchaseDraft(ctx context.Context, instanceCode, state, lastErr string) error {
	_, err := d.sql.ExecContext(ctx,
		`UPDATE purchase_sync SET draft_state=?, last_error=?, updated_at=? WHERE purchase_instance_code=?`,
		state, lastErr, time.Now().Format(time.RFC3339), instanceCode)
	return err
}

// DeletePurchase 删掉某采购的本地留痕（它作废之后用）。
//
// 用途：采购审批"已通过 → 事后被撤回/拒绝"时，它写过的流水行/申请表行都要清掉，
// 本地这条 purchase_sync 也必须一起清 —— 留着它，补漏扫描会以为"这单处理过了"。
func (d *DB) DeletePurchase(ctx context.Context, instanceCode string) error {
	if instanceCode == "" {
		return nil
	}
	_, err := d.sql.ExecContext(ctx,
		`DELETE FROM purchase_sync WHERE purchase_instance_code = ?`, instanceCode)
	return err
}

// PurchaseByLedgerRecord 反查：某条流水行是哪笔采购写的（结算登记单时要用它
// 判断"这笔采购的明细是否都登记完了"）。
func (d *DB) PurchaseByLedgerRecord(ctx context.Context, recordID string) (*PurchaseSync, bool, error) {
	if recordID == "" {
		return nil, false, nil
	}
	var p PurchaseSync
	var ledger, request, flowReg string
	// ledger_record_ids 是 JSON 数组文本；record_id 里不会有 LIKE 的通配符
	err := d.sql.QueryRowContext(ctx, `
		SELECT purchase_instance_code, approval_code, applicant_user_id, purchase_status,
		       project_group, mirror_record_id, ledger_record_ids, request_record_ids,
		       flow_register_codes, invoice_instance_code, draft_state, last_error, created_at, updated_at
		  FROM purchase_sync WHERE ledger_record_ids LIKE ? LIMIT 1`, "%"+recordID+"%").
		Scan(&p.PurchaseInstanceCode, &p.ApprovalCode, &p.ApplicantUserID, &p.PurchaseStatus,
			&p.ProjectGroup, &p.MirrorRecordID, &ledger, &request, &flowReg, &p.InvoiceInstanceCode,
			&p.DraftState, &p.LastError, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if ledger != "" {
		_ = json.Unmarshal([]byte(ledger), &p.LedgerRecordIDs)
	}
	if request != "" {
		_ = json.Unmarshal([]byte(request), &p.RequestRecordIDs)
	}
	if flowReg != "" {
		_ = json.Unmarshal([]byte(flowReg), &p.FlowRegisterCodes)
	}
	return &p, true, nil
}

// PurchaseByInvoice 反查：某个发票收集实例是由哪条采购代建的（发票收齐后要回写流水进度）。
//
// 先查老口径（purchase_sync.invoice_instance_code，一采购一张）；查不到再查明细口径
// （invoice_item，一明细一张）。两种都返回整条采购的留痕。只想知道"这一张发票对应哪个明细"
// 的调用方应当用 InvoiceItemByInvoice，否则会把整笔采购的流水行都算到这一张发票上。
func (d *DB) PurchaseByInvoice(ctx context.Context, invoiceInstanceCode string) (*PurchaseSync, bool, error) {
	if invoiceInstanceCode == "" {
		return nil, false, nil
	}
	var p PurchaseSync
	var ledger, request, flowReg string
	err := d.sql.QueryRowContext(ctx, `
		SELECT purchase_instance_code, approval_code, applicant_user_id, purchase_status,
		       project_group, mirror_record_id, ledger_record_ids, request_record_ids,
		       flow_register_codes, invoice_instance_code, draft_state, last_error, created_at, updated_at
		  FROM purchase_sync WHERE invoice_instance_code = ? LIMIT 1`, invoiceInstanceCode).
		Scan(&p.PurchaseInstanceCode, &p.ApprovalCode, &p.ApplicantUserID, &p.PurchaseStatus,
			&p.ProjectGroup, &p.MirrorRecordID, &ledger, &request, &flowReg, &p.InvoiceInstanceCode,
			&p.DraftState, &p.LastError, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		item, ok, ierr := d.InvoiceItemByInvoice(ctx, invoiceInstanceCode)
		if ierr != nil || !ok {
			return nil, false, ierr
		}
		return d.GetPurchase(ctx, item.PurchaseInstanceCode)
	}
	if err != nil {
		return nil, false, err
	}
	if ledger != "" {
		_ = json.Unmarshal([]byte(ledger), &p.LedgerRecordIDs)
	}
	if request != "" {
		_ = json.Unmarshal([]byte(request), &p.RequestRecordIDs)
	}
	if flowReg != "" {
		_ = json.Unmarshal([]byte(flowReg), &p.FlowRegisterCodes)
	}
	return &p, true, nil
}

// ClearInvoiceLink 把某张发票单与采购的关联清掉（发票单被撤回/拒绝时）。
//
// 为什么需要：采购的发票单是服务代建的，`purchase_sync.invoice_instance_code`
// 是"这张采购已经开过票"的幂等锚点。可这张单被发起人**撤回**（或缺件被拒）之后，
// 锚点还留着 —— 于是采购的流水登记全部完成后，`maybeCreateInvoiceForPurchase`
// 会一直说"发票单已代建过，跳过"，这张采购**再也开不出票**。
//
// 只清关联，不动别的字段；下次"登记全部完成"时会重新开一张（判据见
// pipeline.allLedgerRowsRegistered：必须所有登记单都真的 applied）。
func (d *DB) ClearInvoiceLink(ctx context.Context, invoiceInstanceCode string) (int64, error) {
	if invoiceInstanceCode == "" {
		return 0, nil
	}
	res, err := d.sql.ExecContext(ctx, `
		UPDATE purchase_sync SET invoice_instance_code = '', updated_at = ?
		 WHERE invoice_instance_code = ?`, time.Now().Format(time.RFC3339), invoiceInstanceCode)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return n, err
	}
	m, err := d.ClearInvoiceItemLink(ctx, invoiceInstanceCode)
	return n + m, err
}
