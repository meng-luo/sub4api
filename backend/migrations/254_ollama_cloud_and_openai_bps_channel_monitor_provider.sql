-- Sub4API: 统一重建渠道监控 provider CHECK 约束为 openai_bps ∪ ollama_cloud 的完整并集。
--
-- - 新库顺序执行 243 (ollama_cloud) -> 245 (openai_bps) 后，245 会覆盖掉 ollama_cloud；
-- - 存量库含 openai_bps 行时由 243_0 跳过 243，需要补齐 ollama_cloud；
-- - 存量库无 openai_bps 行时 243 补齐 ollama_cloud 但会覆盖掉 245 的 openai_bps。
-- 本迁移在 245 之后统一收敛为两者共存的 validated 约束，且可重入、零 DML。

DO $$
DECLARE
    monitor_constraint_def TEXT;
    template_constraint_def TEXT;
BEGIN
    SELECT pg_get_constraintdef(c.oid)
      INTO monitor_constraint_def
      FROM pg_constraint c
      JOIN pg_class t ON t.oid = c.conrelid
     WHERE t.relname = 'channel_monitors'
       AND c.conname = 'channel_monitors_provider_check';

    IF monitor_constraint_def IS NULL
       OR position('openai_bps' IN monitor_constraint_def) = 0
       OR position('ollama_cloud' IN monitor_constraint_def) = 0 THEN
        ALTER TABLE channel_monitors
            DROP CONSTRAINT IF EXISTS channel_monitors_provider_check;
        ALTER TABLE channel_monitors
            ADD CONSTRAINT channel_monitors_provider_check
            CHECK (provider IN ('openai', 'openai_bps', 'anthropic', 'gemini', 'grok',
                                'antigravity', 'kimi', 'zhipu', 'deepseek', 'minimax', 'opencode_go',
                                'ollama_cloud'));
    END IF;

    SELECT pg_get_constraintdef(c.oid)
      INTO template_constraint_def
      FROM pg_constraint c
      JOIN pg_class t ON t.oid = c.conrelid
     WHERE t.relname = 'channel_monitor_request_templates'
       AND c.conname = 'channel_monitor_request_templates_provider_check';

    IF template_constraint_def IS NULL
       OR position('openai_bps' IN template_constraint_def) = 0
       OR position('ollama_cloud' IN template_constraint_def) = 0 THEN
        ALTER TABLE channel_monitor_request_templates
            DROP CONSTRAINT IF EXISTS channel_monitor_request_templates_provider_check;
        ALTER TABLE channel_monitor_request_templates
            ADD CONSTRAINT channel_monitor_request_templates_provider_check
            CHECK (provider IN ('openai', 'openai_bps', 'anthropic', 'gemini', 'grok',
                                'antigravity', 'kimi', 'zhipu', 'deepseek', 'minimax', 'opencode_go',
                                'ollama_cloud'));
    END IF;
END $$;
