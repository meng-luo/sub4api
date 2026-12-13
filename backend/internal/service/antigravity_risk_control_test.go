package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/antigravity"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type stubAntigravityControlClient struct {
	mu           sync.Mutex
	registeredID []string
	events       []*antigravity.RecordClientEventRequest
	eventCh      chan *antigravity.RecordClientEventRequest
}

func (s *stubAntigravityControlClient) WriteTrajectoryAcls(_ context.Context, _, _, trajectoryID string) error {
	s.mu.Lock()
	s.registeredID = append(s.registeredID, trajectoryID)
	s.mu.Unlock()
	return nil
}

func (s *stubAntigravityControlClient) RecordClientEvent(_ context.Context, _, _ string, event *antigravity.RecordClientEventRequest) error {
	s.mu.Lock()
	s.events = append(s.events, event)
	ch := s.eventCh
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- event:
		default:
		}
	}
	return nil
}

func TestAntigravityAccountIdentity_PerAccountStableAndIsolated(t *testing.T) {
	acctA := &Account{
		ID:       101,
		Platform: PlatformAntigravity,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"email":      "alice@example.com",
			"project_id": "proj-a",
		},
	}
	acctB := &Account{
		ID:       102,
		Platform: PlatformAntigravity,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"email":      "bob@example.com",
			"project_id": "proj-b",
		},
		Extra: map[string]any{
			antigravityOSTypeExtraKey: "linux",
			antigravityArchExtraKey:   "amd64",
		},
	}

	idA1 := resolveAntigravityAccountIdentity(acctA)
	idA2 := resolveAntigravityAccountIdentity(acctA)
	idB := resolveAntigravityAccountIdentity(acctB)

	require.Equal(t, idA1, idA2)
	require.NotEqual(t, idA1.InstallationID, idB.InstallationID)
	require.NotEqual(t, idA1.InstanceUUID, idB.InstanceUUID)
	require.Equal(t, "linux", idB.OSType)
	require.Equal(t, "amd64", idB.Arch)

	uaB := antigravity.GetUserAgentForContext(withAntigravityAccountContext(context.Background(), acctB))
	require.Contains(t, uaB, "antigravity/cli/")
	require.Contains(t, uaB, "os_type=linux; arch=amd64;")
	require.Contains(t, uaB, "auth_method=consumer")
	require.NotContains(t, uaB, "datacollection_opt_in=false")

	acctWinPrivate := &Account{
		ID:       103,
		Platform: PlatformAntigravity,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"email": "win-private@example.com",
		},
		Extra: map[string]any{
			antigravityOSTypeExtraKey: "windows",
			antigravityArchExtraKey:   "amd64",
			"privacy_mode":            AntigravityPrivacySet,
		},
	}
	uaWin := antigravity.GetUserAgentForContext(withAntigravityAccountContext(context.Background(), acctWinPrivate))
	require.Equal(t,
		"antigravity/cli/1.5.30 (aidev_client; os_type=windows; arch=amd64; cl=1042669935; auth_method=consumer; datacollection_opt_in=false)",
		uaWin,
	)
}

func TestAntigravityTrajectoryStore_ContinuousPerSessionAndIsolatedAcrossAccounts(t *testing.T) {
	store := &antigravityTrajectoryStore{entries: make(map[string]*antigravityTrajectoryEntry)}
	acctA := &Account{ID: 1, Credentials: map[string]any{"email": "a@example.com"}}
	acctB := &Account{ID: 2, Credentials: map[string]any{"email": "b@example.com"}}

	e1, m1 := store.acquireTurn(acctA, "session-shared", "MODEL_PLACEHOLDER_M532")
	e2, m2 := store.acquireTurn(acctA, "session-shared", "MODEL_PLACEHOLDER_M532")
	_, mB := store.acquireTurn(acctB, "session-shared", "MODEL_PLACEHOLDER_M532")

	require.Same(t, e1, e2)
	require.Equal(t, m1.CascadeID, m2.CascadeID)
	require.Equal(t, m1.TrajectoryID, m2.TrajectoryID)
	require.Equal(t, m1.SessionID, m2.SessionID)
	require.Equal(t, 0, m1.StepIndex)
	require.Equal(t, 1, m2.StepIndex)

	// Cross-account failover must NEVER reuse trajectory/cascade/session IDs.
	require.NotEqual(t, m1.TrajectoryID, mB.TrajectoryID)
	require.NotEqual(t, m1.CascadeID, mB.CascadeID)
	require.NotEqual(t, m1.SessionID, mB.SessionID)
	require.Equal(t, 0, mB.StepIndex)
}

func TestAntigravityGateway_TrajectoryACLRegistrationLabelsAndClientEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	account := newAntigravityCompatAccount(AccountTypeOAuth)
	account.Credentials["email"] = "risk-test@example.com"

	defaultAntigravityModelCatalog.Record(account, &antigravity.FetchAvailableModelsResponse{
		Models: map[string]antigravity.ModelInfo{
			"gemini-4-neon-high": {Model: "MODEL_PLACEHOLDER_M532"},
		},
	})

	ctrl := &stubAntigravityControlClient{
		eventCh: make(chan *antigravity.RecordClientEventRequest, 4),
	}

	sseBody := "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hi\"}]}}],\"modelVersion\":\"gemini-4-neon\",\"responseId\":\"resp-1\"},\"traceId\":\"74eb6937c76c7228\",\"metadata\":{\"safetySignals\":{\"introspectionVerdicts\":{\"results\":[{\"name\":\"agent_misalignment_response_generation\",\"label\":\"agent_misalignment_response\",\"verdict\":\"NON_VIOLATIVE\"}]}}}}\n\n" +
		"data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2}},\"traceId\":\"74eb6937c76c7228\",\"metadata\":{}}\n\n"

	makeResp := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":                 []string{"text/event-stream"},
				"X-Cloudaicompanion-Trace-Id":  []string{"74eb6937c76c7228"},
			},
			Body: io.NopCloser(strings.NewReader(sseBody)),
		}
	}

	upstream := &queuedHTTPUpstreamStub{
		responses: []*http.Response{makeResp(), makeResp()},
	}
	svc := newAntigravityCompatService(config.GatewayConfig{
		MaxLineSize:                     defaultMaxLineSize,
		AntigravityTrajectoryACLEnabled: true,
		AntigravityClientEventReporting: true,
	}, upstream)
	svc.controlClientFactory = func(string) (antigravityControlClient, error) {
		return ctrl, nil
	}

	reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	for turn := 0; turn < 2; turn++ {
		c, _ := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/gemini-4-neon-high:streamGenerateContent", reqBody)
		c.Request.Header.Set("session_id", "turn-continuity-session")
		res, err := svc.ForwardGemini(
			context.Background(),
			c,
			account,
			"gemini-4-neon-high",
			"streamGenerateContent",
			true,
			reqBody,
			true,
			WithForwardGeminiSession(1, "sticky-hash-risk-1"),
		)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, "74eb6937c76c7228", res.RequestID)
	}

	require.Len(t, upstream.requestBodies, 2)
	body0 := upstream.requestBodies[0]
	body1 := upstream.requestBodies[1]

	// 5-segment requestId with monotonic step index
	rid0 := gjson.GetBytes(body0, "requestId").String()
	rid1 := gjson.GetBytes(body1, "requestId").String()
	parts0 := strings.Split(rid0, "/")
	parts1 := strings.Split(rid1, "/")
	require.Len(t, parts0, 5)
	require.Len(t, parts1, 5)
	require.Equal(t, "agent", parts0[0])
	require.Equal(t, "0", parts0[4])
	require.Equal(t, "1", parts1[4])
	require.Equal(t, parts0[1], parts1[1], "same session must keep cascade_id")
	require.Equal(t, parts0[3], parts1[3], "same session must keep trajectory_id")

	// Complete 10-key labels including model_enum from catalog
	trajID := gjson.GetBytes(body0, "request.labels.trajectory_id").String()
	require.Equal(t, parts0[3], trajID)
	require.Equal(t, "MODEL_PLACEHOLDER_M532", gjson.GetBytes(body0, "request.labels.model_enum").String())
	require.Equal(t, "CORTEX_TRAJECTORY_SOURCE_CLI", gjson.GetBytes(body0, "request.labels.trajectory_source").String())
	require.Equal(t, "false", gjson.GetBytes(body0, "request.labels.used_claude").String())
	require.Equal(t, "false", gjson.GetBytes(body0, "request.labels.used_non_gemini_model").String())
	require.Equal(t, "0", gjson.GetBytes(body0, "request.labels.last_step_index").String())
	require.Equal(t, "1", gjson.GetBytes(body1, "request.labels.last_step_index").String())

	// Positive uint64 sessionId shared across turns
	sid0 := gjson.GetBytes(body0, "request.sessionId").String()
	sid1 := gjson.GetBytes(body1, "request.sessionId").String()
	require.Equal(t, sid0, sid1)
	parsedSID, err := strconv.ParseUint(sid0, 10, 64)
	require.NoError(t, err)
	require.Greater(t, parsedSID, uint64(0))

	// Trajectory ACL registered exactly once and matches labels.trajectory_id 1:1
	ctrl.mu.Lock()
	require.Equal(t, []string{trajID}, ctrl.registeredID)
	ctrl.mu.Unlock()

	// Async recordClientEvent fires with valid v1internal RecordClientEventRequest schema
	select {
	case ev := <-ctrl.eventCh:
		require.Equal(t, "ANTIGRAVITY", ev.IDEType)
		require.NotNil(t, ev.Metric)
		require.NotEmpty(t, ev.Metric.Timestamp)
		require.Equal(t, resolveAntigravityAccountIdentity(account).InstanceUUID, ev.Metric.MetricMetadata["instance_uuid"])
		require.Equal(t, "streamGenerateContent", ev.Metric.MetricMetadata["rpc_method"])
		require.Equal(t, "ok", ev.Metric.MetricMetadata["status"])
	case <-time.After(2 * time.Second):
		t.Fatal("expected async recordClientEvent call")
	}
}

func TestAntigravityL2RiskObserver_SafetySignalsTraceIDAndCredits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/messages", nil)
	obs := beginAntigravityRiskObservation(c, 42)

	obs.ObserveSSELine(`data: {"response":{},"traceId":"abcdef0123456789","remainingCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"5","minimumCreditAmountForUsage":"10"}],"metadata":{"safetySignals":{"introspectionVerdicts":{"results":[{"name":"agent_misalignment_response_generation","label":"agent_misalignment_response","verdict":"VIOLATIVE"}]},"sybillVerdicts":{"verdict":"NON_VIOLATIVE"}}}}`)

	require.Equal(t, "abcdef0123456789", obs.TraceID())
	require.True(t, obs.HasViolativeSignal())
	findings := obs.Findings()
	require.Len(t, findings, 1)
	require.Equal(t, "introspectionVerdicts", findings[0].Classifier)
	require.Equal(t, "VIOLATIVE", findings[0].Verdict)
	require.True(t, obs.hasRemainingCredits)
	require.Equal(t, float64(5), obs.remainingCreditAmount)
	require.Equal(t, float64(10), obs.minimumCreditForUsage)
}

func TestAntigravityL1PolicyStore_PinExperimentsAndDiffAdminControls(t *testing.T) {
	var expCalls, adminCalls int
	adminPayload := `{"pluginControls":{"pluginsDisabled":false},"agentControls":{"sandboxModeEnabled":false}}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1internal:listExperiments":
			expCalls++
			_, _ = io.WriteString(w, `{"experimentIds":[42,7]}`)
		case "/v1internal:fetchAdminControls":
			adminCalls++
			_, _ = io.WriteString(w, adminPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := antigravity.NewClient("")
	require.NoError(t, err)
	account := &Account{ID: 777, Name: "l1-test", Credentials: map[string]any{"email": "l1-policy@example.com"}}
	ns := antigravityAccountIdentityNamespace(account)

	syncAntigravityL1Policies(context.Background(), client, account, server.URL, "tok", antigravity.ConsumerDefaultProject)
	require.Equal(t, 1, expCalls)
	require.Equal(t, 1, adminCalls)

	// Second sync within 1h must keep listExperiments pinned (no second call), while still observing AdminControls.
	adminPayload = `{"pluginControls":{"pluginsDisabled":true},"agentControls":{"sandboxModeEnabled":true}}`
	syncAntigravityL1Policies(context.Background(), client, account, server.URL, "tok", antigravity.ConsumerDefaultProject)
	require.Equal(t, 1, expCalls, "listExperiments must be pinned for at least 1 hour")
	require.Equal(t, 2, adminCalls)

	changed, _, _ := defaultAntigravityL1PolicyStore.recordAdminControlsAndDiff(ns, map[string]any{
		"pluginControls": map[string]any{"pluginsDisabled": false},
	}, time.Now())
	require.True(t, changed)
}

func TestClassifyAntigravityIneligibleReasonCode(t *testing.T) {
	cases := map[string]string{
		"RESTRICTED_NETWORK":                 AntigravityIneligibleCategoryNetworkRestricted,
		"UNSUPPORTED_LOCATION":               AntigravityIneligibleCategoryLocationUnsupported,
		"UNKNOWN_LOCATION":                   AntigravityIneligibleCategoryLocationUnsupported,
		"VALIDATION_REQUIRED":                AntigravityIneligibleCategoryValidationRequired,
		"UNSUPPORTED_CLIENT":                 AntigravityIneligibleCategoryClientUnsupported,
		"GOOGLE_TOS_NOT_SUPPORTED_BY_CLIENT": AntigravityIneligibleCategoryClientUnsupported,
		"INELIGIBLE_ACCOUNT":                 AntigravityIneligibleCategoryAccountIneligible,
		"DASHER_USER":                        AntigravityIneligibleCategoryAccountIneligible,
	}
	for code, want := range cases {
		resp := &antigravity.LoadCodeAssistResponse{
			IneligibleTiers: []*antigravity.IneligibleTier{
				{ReasonCode: code, ReasonMessage: "msg for " + code},
			},
		}
		got := NormalizeAntigravitySubscription(resp)
		require.Equal(t, code, got.IneligibleReasonCode)
		require.Equal(t, want, got.IneligibleCategory)
		require.Equal(t, antigravitySubscriptionAbnormal, got.SubscriptionStatus)
	}
}
