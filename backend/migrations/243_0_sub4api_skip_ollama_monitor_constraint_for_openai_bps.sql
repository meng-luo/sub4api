-- Sub4API: 上游 243_ollama_cloud_channel_monitor_provider.sql 会重建不含 openai_bps 的
-- 渠道监控 provider CHECK 约束。存量 Sub4API 库若已有 provider = 'openai_bps' 的监控或模板行
-- （由 245_openai_bps_platform.sql 放行），首次执行 243 时约束校验会失败。上游迁移不可修改，
-- 故在 243 之前处理：仅当存在 openai_bps 行时将 243 登记为已应用（使用上游 checksum）。
--
-- 254_ollama_cloud_and_openai_bps_channel_monitor_provider.sql 随后会把两张表的约束统一重建为
-- 同时包含 openai_bps 与 ollama_cloud 的完整并集；无 openai_bps 行（含新库）时不登记，上游
-- 243 正常执行。

INSERT INTO schema_migrations (filename, checksum)
SELECT '243_ollama_cloud_channel_monitor_provider.sql',
       '6d5c11e66f256cda8bd9faa0ae57cf30f06f62beb9341490a54e81e93c81cf5c'
WHERE EXISTS (SELECT 1 FROM channel_monitors WHERE provider = 'openai_bps')
   OR EXISTS (SELECT 1 FROM channel_monitor_request_templates WHERE provider = 'openai_bps')
ON CONFLICT (filename) DO NOTHING;
