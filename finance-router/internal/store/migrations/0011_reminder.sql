-- 0011_reminder.sql —— 周期性提醒的留痕（2026-10-05 用户要求「每 7 天」提醒）
--
-- 两个用途：
--   reminder_log：哪个目标（发票实例 / 流水行）哪天提醒过 —— 用来做"同一目标 7 天内不重复"。
--   task_state  ：周期任务上次跑的时间 —— 存本地库而不是内存，
--                 这样服务重启不会把 7 天的节拍重置（重启即重发是最烦人的那种骚扰）。
CREATE TABLE IF NOT EXISTS reminder_log (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    kind     TEXT NOT NULL,                 -- invoice_waiting | ledger_gap
    target   TEXT NOT NULL,                 -- 发票实例 code / 流水行 record_id
    subject  TEXT NOT NULL DEFAULT '',      -- 人可读的一行摘要（备注/金额）
    detail   TEXT NOT NULL DEFAULT '',      -- 这次缺了什么 / 发给了谁
    sent_at  TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_reminder_kind_target ON reminder_log(kind, target, sent_at);

CREATE TABLE IF NOT EXISTS task_state (
    name        TEXT PRIMARY KEY,
    last_run_at TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT ''
) STRICT;

-- ── 顺带修一处**静默失效**：收支表那一列被改名为「发票收集进度」（去掉"（待配置）"）。
--    我们字典里还是旧名，于是服务的进度写入与读取全部落空 —— 改名在飞书侧是无声的，
--    代码侧不会有任何报错。改名这件事本身由 config 字典修，这里只留审计记录。
INSERT INTO audit_log(at, actor, entity, entity_id, action, detail, row_hash, prev_hash)
SELECT strftime('%Y-%m-%dT%H:%M:%S+08:00', 'now', 'localtime'),
       'system', 'config', 'ledger.invoice_progress', 'field_renamed',
       '收支表列「发票收集进度（待配置）」→「发票收集进度」，字典同步',
       'migration-0011', COALESCE((SELECT row_hash FROM audit_log ORDER BY id DESC LIMIT 1), '')
WHERE NOT EXISTS (SELECT 1 FROM audit_log WHERE action = 'field_renamed'
                    AND entity_id = 'ledger.invoice_progress');
