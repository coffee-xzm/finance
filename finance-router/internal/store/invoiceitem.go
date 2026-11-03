package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// InvoiceItemSync 是「一个明细代建的一张发票单」的本地留痕（表见 migrations/0016）。
//
// 它是新口径（一明细一发票单）的幂等锚点：同一明细只代建一次。
type InvoiceItemSync struct {
	PurchaseInstanceCode string
	ItemIndex            int
	LedgerRecordID       string
	InvoiceInstanceCode  string // 清关联后为空
	State                string // awaiting_applicant / failed
	LastError            string
	CreatedAt            string
	UpdatedAt            string
}

// UpsertInvoiceItem 写入/更新一个明细的发票单留痕。
func (d *DB) UpsertInvoiceItem(ctx context.Context, r InvoiceItemSync) error {
	now := time.Now().Format(time.RFC3339)
	if r.CreatedAt == "" {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO invoice_item (
			purchase_instance_code, item_index, ledger_record_id, invoice_instance_code,
			state, last_error, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(purchase_instance_code, item_index) DO UPDATE SET
			ledger_record_id=excluded.ledger_record_id,
			invoice_instance_code=excluded.invoice_instance_code,
			state=excluded.state,
			last_error=excluded.last_error,
			updated_at=excluded.updated_at`,
		r.PurchaseInstanceCode, r.ItemIndex, r.LedgerRecordID, r.InvoiceInstanceCode,
		r.State, r.LastError, r.CreatedAt, r.UpdatedAt)
	return err
}

// GetInvoiceItem 取某采购第 idx 个明细的发票单留痕；不存在返回 (nil,false,nil)。
func (d *DB) GetInvoiceItem(ctx context.Context, purchaseInstanceCode string, idx int) (*InvoiceItemSync, bool, error) {
	var r InvoiceItemSync
	err := d.sql.QueryRowContext(ctx, `
		SELECT purchase_instance_code, item_index, ledger_record_id, invoice_instance_code,
		       state, last_error, created_at, updated_at
		  FROM invoice_item WHERE purchase_instance_code = ? AND item_index = ?`,
		purchaseInstanceCode, idx).
		Scan(&r.PurchaseInstanceCode, &r.ItemIndex, &r.LedgerRecordID, &r.InvoiceInstanceCode,
			&r.State, &r.LastError, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &r, true, nil
}

// InvoiceItemsOfPurchase 取某采购全部明细的发票单留痕（按明细序号）。
func (d *DB) InvoiceItemsOfPurchase(ctx context.Context, purchaseInstanceCode string) ([]InvoiceItemSync, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT purchase_instance_code, item_index, ledger_record_id, invoice_instance_code,
		       state, last_error, created_at, updated_at
		  FROM invoice_item WHERE purchase_instance_code = ? ORDER BY item_index`, purchaseInstanceCode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InvoiceItemSync
	for rows.Next() {
		var r InvoiceItemSync
		if err := rows.Scan(&r.PurchaseInstanceCode, &r.ItemIndex, &r.LedgerRecordID, &r.InvoiceInstanceCode,
			&r.State, &r.LastError, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// InvoiceItemByInvoice 反查：某张发票单是哪个采购的哪个明细代建的。
func (d *DB) InvoiceItemByInvoice(ctx context.Context, invoiceInstanceCode string) (*InvoiceItemSync, bool, error) {
	if invoiceInstanceCode == "" {
		return nil, false, nil
	}
	var r InvoiceItemSync
	err := d.sql.QueryRowContext(ctx, `
		SELECT purchase_instance_code, item_index, ledger_record_id, invoice_instance_code,
		       state, last_error, created_at, updated_at
		  FROM invoice_item WHERE invoice_instance_code = ? LIMIT 1`, invoiceInstanceCode).
		Scan(&r.PurchaseInstanceCode, &r.ItemIndex, &r.LedgerRecordID, &r.InvoiceInstanceCode,
			&r.State, &r.LastError, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &r, true, nil
}

// InvoiceCodesOfPurchase 列出某采购名下所有发票单 code：新口径的明细发票单 +
// 老口径的整单发票单（purchase_sync.invoice_instance_code）。去重、去空。
func (d *DB) InvoiceCodesOfPurchase(ctx context.Context, purchaseInstanceCode string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(c string) {
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if p, ok, err := d.GetPurchase(ctx, purchaseInstanceCode); err != nil {
		return nil, err
	} else if ok {
		add(p.InvoiceInstanceCode)
	}
	items, err := d.InvoiceItemsOfPurchase(ctx, purchaseInstanceCode)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		add(it.InvoiceInstanceCode)
	}
	return out, nil
}

// ClearInvoiceItemLink 把某张发票单在「明细」口径下的关联清掉（发票单被撤回/拒绝时）。
// 返回受影响的行数。
func (d *DB) ClearInvoiceItemLink(ctx context.Context, invoiceInstanceCode string) (int64, error) {
	if invoiceInstanceCode == "" {
		return 0, nil
	}
	res, err := d.sql.ExecContext(ctx, `
		UPDATE invoice_item SET invoice_instance_code = '', state = '', updated_at = ?
		 WHERE invoice_instance_code = ?`, time.Now().Format(time.RFC3339), invoiceInstanceCode)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
