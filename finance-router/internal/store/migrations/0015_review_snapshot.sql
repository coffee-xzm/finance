-- 0015_review_snapshot.sql —— 「表格 ≡ 链头」的物化视图
--
-- 用户口径（2026-10-16）：
--   · 人工修改也进哈希链（链 = 唯一真相，含服务写入）；
--   · 链里每条记录带**该行的全量版本**（不是只存字段 diff）→ 最终状态代表表格状态、可复原；
--   · 默认**不回写表格**，只留痕 + 告警。
--
-- 为什么还要一张快照表（而不直接从链里取最后一条）：
--   对账是"逐行比对表里现值 vs 上次记录"，每行都要读一次链头；物化一份既省查询，
--   又能一眼看出"链头对应哪条链记录（chain_id）"。快照**可从链完全重建**，
--   所以它只是缓存，不是真相。
CREATE TABLE IF NOT EXISTS review_snapshot (
    record_id     TEXT PRIMARY KEY,
    instance_code TEXT NOT NULL DEFAULT '',
    -- version_hash = sha256(规范化后的全量字段 JSON)；先比哈希，不同再逐字段 diff
    version_hash  TEXT NOT NULL DEFAULT '',
    -- fields_json 是链头那一版的全量字段（已规范化：附件只留 file_token/name，去掉会过期的 url）
    fields_json   TEXT NOT NULL DEFAULT '',
    -- 这一版对应 audit_log.id（0 = 还没写进链）
    chain_id      INTEGER NOT NULL DEFAULT 0,
    seen_at       TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_review_snapshot_instance ON review_snapshot(instance_code);

-- 按行查历史（review-history）要快
CREATE INDEX IF NOT EXISTS idx_audit_entity ON audit_log(entity, entity_id);
