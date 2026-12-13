package antigravity

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestControlPlane_RPCsAndMinimalHeaders(t *testing.T) {
	var seenPaths []string
	var seenTrajID string
	var seenEvent RecordClientEventRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		require.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Empty(t, r.Header.Get("X-Goog-Api-Client"), "CCPA control plane must not send conflicting gl-node header")
		require.Contains(t, r.Header.Get("User-Agent"), "antigravity/cli/")
		require.Contains(t, r.Header.Get("User-Agent"), "os_type=linux; arch=amd64;")

		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1internal:writeTrajectoryAcls":
			var req WriteTrajectoryAclsRequest
			require.NoError(t, json.Unmarshal(raw, &req))
			seenTrajID = req.TrajectoryID
			_, _ = io.WriteString(w, `{}`)
		case "/v1internal:listExperiments":
			_, _ = io.WriteString(w, `{"experimentIds":[1001,2002]}`)
		case "/v1internal:fetchAdminControls":
			_, _ = io.WriteString(w, `{"adminControlsApplicable":true,"disableTelemetry":true,"secureModeEnabled":true,"agentSetting":{"agyAllowedModels":["gemini-4-carbon-medium"]},"mcpSetting":{"mcpEnabled":true},"turboModeSetting":{"terminalAutoExecutionEnabled":false},"browserSetting":{"browserEnabled":true},"cliFeatureSetting":{"unmanagedCapabilitiesEnabled":false},"adminControls":{"agentControls":{"sandboxModeEnabled":true},"mcpControls":{"mcpEnabled":true,"mcpAllowlist":{"servers":["internal"]}},"pluginControls":{"pluginsDisabled":true}}}`)
		case "/v1internal:recordClientEvent":
			require.Contains(t, string(raw), `"md":`, "CodeAssistMetric.metric_metadata must serialize with proto3 json_name \"md\"")
			require.NotContains(t, string(raw), `"metricMetadata":`)
			require.NoError(t, json.Unmarshal(raw, &seenEvent))
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := NewClient("")
	require.NoError(t, err)

	ctx := WithUserAgentProfile(context.Background(), UserAgentProfile{
		OSType:     "linux",
		Arch:       "amd64",
		AuthMethod: "consumer",
	})

	require.NoError(t, client.WriteTrajectoryAcls(ctx, server.URL, "test-token", "traj-uuid-1"))
	require.Equal(t, "traj-uuid-1", seenTrajID)

	expResp, err := client.ListExperiments(ctx, server.URL, "test-token", ConsumerDefaultProject)
	require.NoError(t, err)
	require.Equal(t, []int64{1001, 2002}, expResp.ExperimentIDs)

	adminResp, adminRaw, err := client.FetchAdminControls(ctx, server.URL, "test-token", ConsumerDefaultProject)
	require.NoError(t, err)
	require.True(t, adminResp.AdminControlsApplicable)
	require.True(t, adminResp.DisableTelemetry)
	require.True(t, adminResp.SecureModeEnabled)
	require.NotNil(t, adminResp.EffectiveAgentControls())
	require.True(t, adminResp.EffectiveAgentControls().SandboxModeEnabled)
	require.NotNil(t, adminResp.EffectiveMCPControls())
	require.NotEmpty(t, adminResp.EffectiveMCPControls().MCPAllowlist)
	require.NotEmpty(t, adminResp.AgentSetting)
	require.NotNil(t, adminResp.EffectivePluginControls())
	require.True(t, adminResp.EffectivePluginControls().PluginsDisabled)
	require.NotEmpty(t, adminRaw)

	require.NoError(t, client.RecordClientEvent(ctx, server.URL, "test-token", &RecordClientEventRequest{
		Project: ConsumerDefaultProject,
		IDEType: "ANTIGRAVITY",
		Metric: &CodeAssistMetric{
			Timestamp: "2026-12-13T07:00:00Z",
			MetricMetadata: map[string]string{
				"instance_uuid":    "inst-uuid-1",
				"instance_version": DefaultUserAgentVersion,
				"rpc_method":       "streamGenerateContent",
				"status":           "ok",
				"duration_ms":      "123",
			},
		},
	}))
	require.Equal(t, ConsumerDefaultProject, seenEvent.Project)
	require.Equal(t, "ANTIGRAVITY", seenEvent.IDEType)
	require.NotNil(t, seenEvent.Metric)
	require.Equal(t, "inst-uuid-1", seenEvent.Metric.MetricMetadata["instance_uuid"])
	require.Equal(t, "123", seenEvent.Metric.MetricMetadata["duration_ms"])
	require.Equal(t, []string{
		"/v1internal:writeTrajectoryAcls",
		"/v1internal:listExperiments",
		"/v1internal:fetchAdminControls",
		"/v1internal:recordClientEvent",
	}, seenPaths)
}

func TestRequestEnvelope_RequestIDLabelsAndPositiveSessionID(t *testing.T) {
	req := &ClaudeRequest{
		Model:     "claude-opus-5-5-high",
		MaxTokens: 1024,
		Metadata:  &ClaudeMetadata{UserID: "user_secret_claude_code_session_12345"},
		Messages: []ClaudeMessage{
			{Role: "user", Content: json.RawMessage(`"hello"`)},
		},
	}

	opts := DefaultTransformOptions()
	opts.EnvelopeMeta = &RequestEnvelopeMeta{
		CascadeID:     "11111111-1111-4111-8111-111111111111",
		RootCascadeID: "11111111-1111-4111-8111-111111111111",
		TrajectoryID:  "22222222-2222-4222-8222-222222222222",
		StepIndex:     3,
		ModelEnum:     "MODEL_PLACEHOLDER_M532",
		TimestampMs:   1796712460429,
	}

	raw, err := TransformClaudeToGeminiWithOptions(req, ConsumerDefaultProject, "claude-opus-5-5-high", opts)
	require.NoError(t, err)

	var v1 V1InternalRequest
	require.NoError(t, json.Unmarshal(raw, &v1))

	require.Equal(t, "agent/11111111-1111-4111-8111-111111111111/1796712460429/22222222-2222-4222-8222-222222222222/3", v1.RequestID)
	require.NotContains(t, v1.Request.SessionID, "claude_code")
	require.False(t, strings.HasPrefix(v1.Request.SessionID, "-"), "sessionId must be a positive uint64 string")
	parsedSessionID, err := strconv.ParseUint(v1.Request.SessionID, 10, 64)
	require.NoError(t, err)
	require.Greater(t, parsedSessionID, uint64(0))

	labels := v1.Request.Labels
	require.Equal(t, "11111111-1111-4111-8111-111111111111", labels["cascade_id"])
	require.Equal(t, "11111111-1111-4111-8111-111111111111", labels["root_cascade_id"])
	require.Equal(t, "22222222-2222-4222-8222-222222222222", labels["trajectory_id"])
	require.Equal(t, "22222222-2222-4222-8222-222222222222-3", labels["request_id"])
	require.Equal(t, "3", labels["last_step_index"])
	require.Equal(t, "MODEL_PLACEHOLDER_M532", labels["model_enum"])
	require.Equal(t, "CORTEX_TRAJECTORY_SOURCE_CLI", labels["trajectory_source"])
	require.Equal(t, "true", labels["used_claude"])
	require.Equal(t, "true", labels["used_claude_conservative"])
	require.Equal(t, "true", labels["used_non_gemini_model"])

	// Non-adversarial boundary text & no fake DefaultStopSequences
	require.NotNil(t, v1.Request.GenerationConfig)
	require.Empty(t, v1.Request.GenerationConfig.StopSequences)
	for _, p := range v1.Request.SystemInstruction.Parts {
		require.NotContains(t, p.Text, "internal initialization logs")
	}
}

func TestNeonThinkingConfigAndMaxOutputTokens(t *testing.T) {
	req := &ClaudeRequest{
		Model:        "gemini-4-neon-high",
		MaxTokens:    200000,
		Thinking:     &ThinkingConfig{Type: "adaptive"},
		OutputConfig: &ClaudeOutputConfig{Effort: "xhigh"},
	}
	cfg := buildGenerationConfig(req)
	require.Equal(t, 200000, cfg.MaxOutputTokens)
	require.NotNil(t, cfg.ThinkingConfig)
	require.True(t, cfg.ThinkingConfig.IncludeThoughts)
	require.Equal(t, "EXTRA_HIGH", cfg.ThinkingConfig.ThinkingLevel)
	require.Zero(t, cfg.ThinkingConfig.ThinkingBudget)
}

func TestExtractUpstreamTraceID(t *testing.T) {
	h := http.Header{}
	h.Set("x-request-id", "req-fallback")
	require.Equal(t, "req-fallback", ExtractUpstreamTraceID(h))

	h.Set("x-cloudaicompanion-trace-id", "74eb6937c76c7228")
	require.Equal(t, "74eb6937c76c7228", ExtractUpstreamTraceID(h))
}

func TestNewClient_ReusesPooledTransportForProxy(t *testing.T) {
	c1, err := NewClient("http://127.0.0.1:8888")
	require.NoError(t, err)
	c2, err := NewClient("http://127.0.0.1:8888")
	require.NoError(t, err)
	require.NotNil(t, c1.httpClient.Transport)
	require.Same(t, c1.httpClient.Transport, c2.httpClient.Transport)
}

func TestRefusalFinishReasonsIncludesModelArmorAndJailbreak(t *testing.T) {
	for _, reason := range []string{"MODEL_ARMOR", "JAILBREAK"} {
		require.Equal(t, "refusal", claudeStopReason(reason, false), "reason=%s", reason)
	}
	require.Equal(t, "end_turn", claudeStopReason("OTHER", false))
}
