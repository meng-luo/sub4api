//go:build unit

package service

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestParseCodexUsageHeaders_SupportsResetAtAndActiveLimitPrefix(t *testing.T) {
	futurePrimary := time.Now().Add(3600 * time.Second).Unix()
	futureSecondary := time.Now().Add(600 * time.Second).Unix()

	h := http.Header{}
	// Codex 0.177.4 converts '_' -> '-' when deriving header prefix from x-codex-active-limit.
	h.Set("x-codex-active-limit", "codex_bengalfox")
	h.Set("x-codex-bengalfox-primary-used-percent", "42.5")
	h.Set("x-codex-bengalfox-primary-reset-at", strconv.FormatInt(futurePrimary, 10))
	h.Set("x-codex-bengalfox-primary-window-minutes", "10080")
	h.Set("x-codex-bengalfox-secondary-used-percent", "15")
	h.Set("x-codex-bengalfox-secondary-reset-at", strconv.FormatInt(futureSecondary, 10))
	h.Set("x-codex-bengalfox-secondary-window-minutes", "300")
	// Default codex bucket has a different legacy reset-after-seconds; active bucket's reset-at must win.
	h.Set("x-codex-primary-reset-after-seconds", "99")

	snap := ParseCodexRateLimitHeaders(h)
	require.NotNil(t, snap)
	require.NotNil(t, snap.PrimaryUsedPercent)
	require.InDelta(t, 42.5, *snap.PrimaryUsedPercent, 0.01)
	require.NotNil(t, snap.PrimaryResetAfterSeconds)
	require.InDelta(t, 3600, *snap.PrimaryResetAfterSeconds, 5)
	require.NotNil(t, snap.SecondaryUsedPercent)
	require.InDelta(t, 15, *snap.SecondaryUsedPercent, 0.01)
	require.NotNil(t, snap.SecondaryResetAfterSeconds)
	require.InDelta(t, 600, *snap.SecondaryResetAfterSeconds, 5)
}

func TestWriteOpenAIPassthroughResponseHeaders_ForwardsCodex0177RateLimitAndCreditsHeaders(t *testing.T) {
	src := http.Header{}
	src.Set("x-codex-active-limit", "codex_pro")
	src.Set("x-codex-primary-reset-at", "1800000000")
	src.Set("x-codex-credits-has-credits", "true")
	src.Set("x-codex-credits-balance", "12.50")
	src.Set("x-codex-safety-buffering-enabled", "true")
	src.Set("x-codex-pro-primary-used-percent", "33")
	src.Set("x-codex-pro-primary-reset-at", "1800001234")
	// Sibling feature-scoped bucket present alongside active limit must also be forwarded.
	src.Set("x-codex-bengalfox-primary-used-percent", "12")
	src.Set("x-codex-bengalfox-primary-reset-at", "1800005678")

	dst := http.Header{}
	writeOpenAIPassthroughResponseHeaders(dst, src, nil)

	require.Equal(t, "codex_pro", dst.Get("X-Codex-Active-Limit"))
	require.Equal(t, "1800000000", dst.Get("X-Codex-Primary-Reset-At"))
	require.Equal(t, "true", dst.Get("X-Codex-Credits-Has-Credits"))
	require.Equal(t, "12.50", dst.Get("X-Codex-Credits-Balance"))
	require.Equal(t, "true", dst.Get("X-Codex-Safety-Buffering-Enabled"))
	require.Equal(t, "33", dst.Get("X-Codex-Pro-Primary-Used-Percent"))
	require.Equal(t, "1800001234", dst.Get("X-Codex-Pro-Primary-Reset-At"))
	require.Equal(t, "12", dst.Get("X-Codex-Bengalfox-Primary-Used-Percent"))
	require.Equal(t, "1800005678", dst.Get("X-Codex-Bengalfox-Primary-Reset-At"))
}

func TestBuildOpenAIWSPrewarmClientMetadata_AlignsWithCodex0177(t *testing.T) {
	orig := map[string]any{
		"session_id":   "sess-1",
		"turn_id":      "turn-1",
		"root_turn_id": "turn-1",
		openAIWSTurnMetadataHeader: `{"session_id":"sess-1","turn_id":"turn-1","request_kind":"turn","root_turn_id":"turn-1","turn_trigger":"exec","turn_started_at_unix_ms":1700000000,"model":"gpt-6.3-astra"}`,
	}
	prewarmed, ok := buildOpenAIWSPrewarmClientMetadata(orig).(map[string]any)
	require.True(t, ok)
	require.Equal(t, "", prewarmed["turn_id"])
	_, hasRoot := prewarmed["root_turn_id"]
	require.False(t, hasRoot)

	tmRaw, _ := prewarmed[openAIWSTurnMetadataHeader].(string)
	require.Equal(t, "prewarm", gjson.Get(tmRaw, "request_kind").String())
	require.Equal(t, "", gjson.Get(tmRaw, "turn_id").String())
	require.False(t, gjson.Get(tmRaw, "root_turn_id").Exists())
	require.False(t, gjson.Get(tmRaw, "turn_trigger").Exists())
	require.False(t, gjson.Get(tmRaw, "turn_started_at_unix_ms").Exists())
	// Original map must not be mutated.
	require.Equal(t, "turn-1", orig["turn_id"])
	require.Equal(t, "turn-1", orig["root_turn_id"])
}

func TestCodexGPT63AndGPT6SolDescriptorAlignment(t *testing.T) {
	d63 := newConfiguredCodexModelDescriptor("gpt-6.3-astra")
	require.NotEmpty(t, d63.ModelMessages.PersistentTurnBudget, "gpt-6.3-astra must retain persistent_turn_budget on typed struct")

	levels6Sol := configuredCodexGPTReasoningLevels("gpt-6-sol")
	var efforts []string
	for _, lv := range levels6Sol {
		efforts = append(efforts, lv.Effort)
	}
	require.Contains(t, efforts, "ultra")
}

func TestNormalizeClaudeOAuthRequestBody_SkipsTemperatureOnOpus47And48(t *testing.T) {
	for _, model := range []string{
		"claude-opus-4-7",
		"claude-opus-4-8",
		"claude-opus-4-8@20260529",
		"us.anthropic.claude-opus-5-5-v1:0",
		"claude-opus-5-5",
		"claude-fable-5-2",
		"claude-mythos-5-2",
	} {
		require.True(t, claude.RejectsTemperature(model), "RejectsTemperature should be true for %s", model)
		body := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`)
		out, _ := normalizeClaudeOAuthRequestBody(body, model, claudeOAuthNormalizeOptions{})
		require.False(t, gjson.GetBytes(out, "temperature").Exists(), "must not inject temperature for %s", model)
	}
}

func TestGenerateSessionString_IncludesCCEntrypoint(t *testing.T) {
	raw, err := generateSessionString()
	require.NoError(t, err)
	var m map[string]string
	require.NoError(t, json.Unmarshal([]byte(raw), &m))
	require.Equal(t, "cli", m["cc_entrypoint"])
}

func TestClaude21346BetaAlignmentAndLegacyFallbackSanitize(t *testing.T) {
	s := newTestGatewayServiceForBeta(false)
	hdr := http.Header{}
	hdr.Set("anthropic-beta", claude.BetaStructuredOutputs20251215)

	final, ok := s.computeFinalAnthropicBeta("oauth", true, "claude-opus-5-5", hdr, []byte(`{}`), nil)
	require.True(t, ok)
	require.True(t, anthropicBetaTokensContains(final, claude.BetaThinkingTokenCount))
	require.True(t, anthropicBetaTokensContains(final, claude.BetaAdvancedToolUse))
	require.True(t, anthropicBetaTokensContains(final, claude.BetaStructuredOutputs20251215))

	bodyWithFallbacks := []byte(`{"model":"claude-sonnet-4-6","fallbacks":[{"model":"claude-haiku-4-5"}],"fallback_credit_token":"tok_1","messages":[]}`)
	sanitized, changed := sanitizeAnthropicBodyForBetaTokens(bodyWithFallbacks, claude.BetaServerSideFallbackLegacy)
	require.False(t, changed)
	require.True(t, gjson.GetBytes(sanitized, "fallbacks").Exists())
	require.True(t, gjson.GetBytes(sanitized, "fallback_credit_token").Exists())
}

func TestAntigravityTierAliases_PricingNormalization(t *testing.T) {
	require.Equal(t, "claude-opus-5-5", normalizeAntigravityClaudeTierAlias("claude-opus-5-5-max"))
	require.Equal(t, "claude-sonnet-5-5", normalizeAntigravityClaudeTierAlias("claude-sonnet-5-5-max"))
	require.Equal(t, "gemini-4-hydrogen", normalizeGeminiThinkingTierAlias("gemini-4-hydrogen-low"))
	require.Equal(t, "gemini-4-hydrogen", normalizeGeminiThinkingTierAlias("gemini-4-hydrogen-xhigh"))
	require.Equal(t, "gemini-4-hydrogen", normalizeGeminiThinkingTierAlias("gemini-4-hydrogen-tiered-xhigh"))
}
