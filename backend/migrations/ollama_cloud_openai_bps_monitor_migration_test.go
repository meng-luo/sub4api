package migrations

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSub4APIOllamaCloudOpenAIBPSMonitorMigrations(t *testing.T) {
	upstreamContent, err := FS.ReadFile(ollamaCloudMonitorProviderMigrationFile)
	require.NoError(t, err)
	upstreamSum := sha256.Sum256([]byte(strings.TrimSpace(string(upstreamContent))))
	upstreamHex := hex.EncodeToString(upstreamSum[:])

	skipContent, err := FS.ReadFile("243_0_sub4api_skip_ollama_monitor_constraint_for_openai_bps.sql")
	require.NoError(t, err)
	skipSQL := executableSQL(skipContent)
	require.Contains(t, skipSQL, "'243_ollama_cloud_channel_monitor_provider.sql'")
	require.Contains(t, skipSQL, upstreamHex)
	require.Contains(t, skipSQL, "provider = 'openai_bps'")
	require.Contains(t, skipSQL, "ON CONFLICT (filename) DO NOTHING")

	unionContent, err := FS.ReadFile("254_ollama_cloud_and_openai_bps_channel_monitor_provider.sql")
	require.NoError(t, err)
	unionSQL := executableSQL(unionContent)
	require.Contains(t, unionSQL, "channel_monitors_provider_check")
	require.Contains(t, unionSQL, "channel_monitor_request_templates_provider_check")
	require.Equal(t, 2, strings.Count(unionSQL, "ADD CONSTRAINT"))
	require.Equal(t, 2, strings.Count(unionSQL,
		"CHECK (provider IN ('openai', 'openai_bps', 'anthropic', 'gemini', 'grok', 'antigravity', 'kimi', 'zhipu', 'deepseek', 'minimax', 'opencode_go', 'ollama_cloud'))"))
	require.NotContains(t, unionSQL, "NOT VALID")
	require.NotRegexp(t, dmlStatementPattern, unionSQL)
}
