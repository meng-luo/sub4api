//go:build unit

package service

import (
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
	h.Set("x-codex-active-limit", "codex_other")
	h.Set("x-codex_other-primary-used-percent", "42.5")
	h.Set("x-codex_other-primary-reset-at", strconv.FormatInt(futurePrimary, 10))
	h.Set("x-codex_other-primary-window-minutes", "10080")
	h.Set("x-codex_other-secondary-used-percent", "15")
	h.Set("x-codex_other-secondary-reset-at", strconv.FormatInt(futureSecondary, 10))
	h.Set("x-codex_other-secondary-window-minutes", "300")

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
	src.Set("x-codex_pro-primary-used-percent", "33")
	src.Set("x-codex_pro-primary-reset-at", "1800001234")

	dst := http.Header{}
	writeOpenAIPassthroughResponseHeaders(dst, src, nil)

	require.Equal(t, "codex_pro", dst.Get("X-Codex-Active-Limit"))
	require.Equal(t, "1800000000", dst.Get("X-Codex-Primary-Reset-At"))
	require.Equal(t, "true", dst.Get("X-Codex-Credits-Has-Credits"))
	require.Equal(t, "12.50", dst.Get("X-Codex-Credits-Balance"))
	require.Equal(t, "true", dst.Get("X-Codex-Safety-Buffering-Enabled"))
	require.Equal(t, "33", dst.Get("X-Codex_pro-Primary-Used-Percent"))
	require.Equal(t, "1800001234", dst.Get("X-Codex_pro-Primary-Reset-At"))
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
	for _, model := range []string{"claude-opus-4-7", "claude-opus-4-8", "claude-opus-5-5", "claude-fable-5-2", "claude-mythos-5-2"} {
		body := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`)
		out, _ := normalizeClaudeOAuthRequestBody(body, model, claudeOAuthNormalizeOptions{})
		require.False(t, gjson.GetBytes(out, "temperature").Exists(), "must not inject temperature for %s", model)
	}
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
