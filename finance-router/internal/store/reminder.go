package store

import (
	"context"
	"time"
)

// ReminderKind 是提醒的类别（写进 reminder_log.kind）。
const (
	// ReminderInvoiceWaiting：发票收集单停在"待提交"。
	ReminderInvoiceWaiting = "invoice_waiting"
	// ReminderLedgerGap：收支表有行缺字段（且这一行不是服务写的）。
	ReminderLedgerGap = "ledger_gap"
	// ReminderPurchaseBalance：采购通过后把所属项目组的可用余额私信给提交人。
	// ★ 它同时是**幂等锚点**：同一个采购实例只发一次（事件重放不重复发）。
	ReminderPurchaseBalance = "purchase_balance"
)

// Reminder 是一条提醒留痕。
type Reminder struct {
	ID      int64
	Kind    string
	Target  string
	Subject string
	Detail  string
	SentAt  string
}

// LastReminderAt 返回某目标上次被提醒的时间（零值 = 从没提醒过）。
//
// 用途：周期任务靠它做"同一目标 N 天内不重复提醒"。
func (d *DB) LastReminderAt(ctx context.Context, kind, target string) (time.Time, error) {
	var s string
	err := d.sql.QueryRowContext(ctx,
		`SELECT sent_at FROM reminder_log WHERE kind=? AND target=? ORDER BY sent_at DESC LIMIT 1`,
		kind, target).Scan(&s)
	if err != nil {
		// sql.ErrNoRows 与其它错误都当作"没提醒过"，但要把真错误暴露出来
		if isNoRows(err) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	return parseTime(s), nil
}

// RecordReminder 记一条提醒（成功发出去之后才调用）。
func (d *DB) RecordReminder(ctx context.Context, r Reminder) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO reminder_log(kind, target, subject, detail, sent_at) VALUES (?,?,?,?,?)`,
		r.Kind, r.Target, r.Subject, r.Detail, now())
	return err
}

// RemindedWithin 判断某目标在 window 内是否已提醒过。
func (d *DB) RemindedWithin(ctx context.Context, kind, target string, window time.Duration) (bool, error) {
	at, err := d.LastReminderAt(ctx, kind, target)
	if err != nil || at.IsZero() {
		return false, err
	}
	return time.Since(at) < window, nil
}

// TaskLastRun 返回周期任务上次跑的时间（零值 = 从没跑过）。
func (d *DB) TaskLastRun(ctx context.Context, name string) (time.Time, error) {
	var s string
	err := d.sql.QueryRowContext(ctx,
		`SELECT last_run_at FROM task_state WHERE name=?`, name).Scan(&s)
	if err != nil {
		if isNoRows(err) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	return parseTime(s), nil
}

// SetTaskLastRun 记下周期任务这次跑的时间。
func (d *DB) SetTaskLastRun(ctx context.Context, name, detail string) error {
	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO task_state(name, last_run_at, detail) VALUES (?,?,?)
		ON CONFLICT(name) DO UPDATE SET last_run_at=excluded.last_run_at, detail=excluded.detail`,
		name, now(), detail)
	return err
}

func isNoRows(err error) bool {
	return err != nil && err.Error() == "sql: no rows in result set"
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
