-- 0012_dup_verdict.sql —— 「重复报销」判定落库（2026-10-12 用户要求）
--
-- 用户原话：「如果是审出了发票重复，对核对结果标记重复」。
-- 抽取阶段命中"同一张图已在别的实例入库"时，以前只把 manifest 写掉、整单跳过 ——
-- 那张单在「报销核对」里要么没有行，要么停在"缺件"，看不出被拦的原因。
-- 这里把判定落进本地库，同步时就能写「核对结果=重复」：
--   dup_owner = 首次提交这张图的实例 code（人要知道该找谁核）。
ALTER TABLE submission ADD COLUMN dup_owner TEXT NOT NULL DEFAULT '';
