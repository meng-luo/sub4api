package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type challengeHarvestAccountRepo struct {
	AccountRepository
	account *Account
}

func (r *challengeHarvestAccountRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.account, nil
}

func (r *challengeHarvestAccountRepo) UpdateExtra(_ context.Context, _ int64, extra map[string]any) error {
	if r.account.Extra == nil {
		r.account.Extra = make(map[string]any)
	}
	for key, value := range extra {
		r.account.Extra[key] = value
	}
	return nil
}

type challengeHarvestProxyRepo struct{ ProxyRepository }

func (r *challengeHarvestProxyRepo) ListActive(context.Context) ([]Proxy, error) {
	return []Proxy{{ID: 1, Name: "test", Protocol: "http", Host: "proxy.example.com", Port: 8080, Status: StatusActive}}, nil
}

type challengeHarvestHistory struct {
	CodexTicketAttemptRepository
	attempts []CodexTicketAttempt
}

func (r *challengeHarvestHistory) TryLock(context.Context, int64, string) (func(), bool, error) {
	return func() {}, true, nil
}

func (r *challengeHarvestHistory) Insert(_ context.Context, attempt *CodexTicketAttempt) error {
	r.attempts = append(r.attempts, *attempt)
	return nil
}

func challengeHarvestService(t *testing.T, upstream HTTPUpstream) (*OpenAIGatewayService, *Account, *challengeHarvestHistory) {
	t.Helper()
	account := ticketTestAccount(41)
	svc := ticketTestService(t, config.OpenAICodexTicketConfig{Enabled: true}, upstream)
	svc.accountRepo = &challengeHarvestAccountRepo{account: account}
	svc.settingService = &SettingService{settingRepo: newRuntimeSettingRepoStub(), proxyRepo: &challengeHarvestProxyRepo{}}
	history := &challengeHarvestHistory{}
	svc.openaiCodexTicketHistory = history
	return svc, account, history
}

func challengeHarvestResponse(t *testing.T, text string) *http.Response {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"type": "response.output_text.delta", "delta": text})
	require.NoError(t, err)
	response := codexTicketResponse()
	response.Body = io.NopCloser(strings.NewReader("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	return response
}

func TestCodexTicketChallengeRequestHistoryAndPredictionAgree(t *testing.T) {
	raw, err := os.ReadFile("testdata/modeltrace_gpt_reference.json")
	require.NoError(t, err)
	var samples []struct{ Model, Text string }
	require.NoError(t, json.Unmarshal(raw, &samples))
	var output string
	for _, sample := range samples {
		if sample.Model == "gpt-6-astra" {
			output = sample.Text
		}
	}
	require.NotEmpty(t, output)

	var prompts []string
	upstream := &codexTicketFuncUpstream{do: func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assertCodexOutboundProbeIdentity(t, body, req.Header)
		prompts = append(prompts, gjson.GetBytes(body, "input.4.content.0.text").String())
		return challengeHarvestResponse(t, output), nil
	}}
	svc, account, history := challengeHarvestService(t, upstream)
	for index, trigger := range []string{"automatic", "manual", "diagnostic"} {
		count := []int{292, 310, 332}[index]
		var sent ModelTraceChallenge
		generated := 0
		result, err := svc.runCodexTicketAttemptWithChallengeGenerator(context.Background(), account, "gpt-6-astra", trigger, func() (ModelTraceChallenge, error) {
			generated++
			challenge, err := newModelTraceChallenge(bytes.NewReader([]byte{byte(count - 292), byte(index), 0, 0, 0}))
			sent = challenge
			return challenge, err
		})
		require.NoError(t, err)
		require.Equal(t, 1, generated)
		require.Equal(t, "success", result.Outcome)
		require.True(t, result.HistoryRecorded)
		require.Len(t, prompts, index+1)
		require.Equal(t, sent.Prompt, prompts[index])
		require.Contains(t, prompts[index], fmt.Sprintf(" %d 个 ", count))
		require.Equal(t, count, *result.ChallengeExpectedCount)
		require.Len(t, history.attempts, index+1)
		require.Equal(t, count, *history.attempts[index].ChallengeExpectedCount)
		require.Equal(t, trigger, history.attempts[index].Trigger)
		require.Equal(t, "gpt-6-astra", result.FingerprintPredictedModel)
	}
}

func TestCodexTicketChallengeUsesSelectedCountForMinimumOutput(t *testing.T) {
	// 170 numbers meet ceil(292 * .55), but not ceil(332 * .55).
	for _, count := range []int{292, 332} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			calls := 0
			upstream := &codexTicketFuncUpstream{do: func(*http.Request) (*http.Response, error) {
				calls++
				return challengeHarvestResponse(t, strings.Repeat("1 ", 170)), nil
			}}
			svc, account, history := challengeHarvestService(t, upstream)
			result, err := svc.runCodexTicketAttemptWithChallengeGenerator(context.Background(), account, "gpt-6-astra", "manual", func() (ModelTraceChallenge, error) {
				return newModelTraceChallenge(bytes.NewReader([]byte{byte(count - 292), 0, 0, 0, 0}))
			})
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Equal(t, 170, *result.ParsedNumberCount)
			require.Equal(t, count, *history.attempts[0].ChallengeExpectedCount)
			if count == 332 {
				require.Equal(t, "miss", result.Outcome)
				require.Equal(t, "insufficient_numbers", result.ReasonCode)
			} else {
				require.NotEqual(t, "insufficient_numbers", result.ReasonCode)
				require.NotEmpty(t, result.FingerprintPredictedModel)
			}
		})
	}
}

func TestCodexTicketChallengeFailureRecordsErrorWithoutRequest(t *testing.T) {
	upstream := &codexTicketFuncUpstream{do: func(*http.Request) (*http.Response, error) {
		t.Fatal("failed challenge must not send an upstream request")
		return nil, nil
	}}
	svc, account, history := challengeHarvestService(t, upstream)
	result, err := svc.runCodexTicketAttemptWithChallengeGenerator(context.Background(), account, "gpt-6-astra", "manual", func() (ModelTraceChallenge, error) {
		return newModelTraceChallenge(bytes.NewReader(nil))
	})
	require.NoError(t, err)
	require.Equal(t, "error", result.Outcome)
	require.Equal(t, "challenge_generation_failed", result.ReasonCode)
	require.Nil(t, result.ChallengeExpectedCount)
	require.Nil(t, result.HTTPStatus)
	require.True(t, result.HistoryRecorded)
	require.Len(t, history.attempts, 1)
	require.Equal(t, result.ReasonCode, history.attempts[0].ReasonCode)
	_, busy := svc.openaiCodexTicketInFlight.Load(openAICodexTicketKey(account.ID, "gpt-6-astra"))
	require.False(t, busy)
	_, scheduled := svc.openaiCodexTicketNextAttempt.Load(openAICodexTicketKey(account.ID, "gpt-6-astra"))
	require.True(t, scheduled)
}

func TestCodexTicketHarvestRecordsSanitizedUpstreamError(t *testing.T) {
	for _, test := range []struct {
		name, contentType, response, code, message string
	}{
		{"structured", "application/json", `{"error":{"code":"invalid_request_error","message":"Unsupported model. Bearer opaque; route socks5://user:private@proxy.test; state response-state; cookie response-cookie; token echoed-token"},"access_token":"ignored"}`, "invalid_request_error", "Unsupported model."},
		{"ChatGPT detail", "application/json", `{"detail":"The requested model is not supported."}`, "", "The requested model is not supported."},
		{"HTML", "text/html; charset=utf-8", `<html>Unexpected response with private content</html>`, "", "Upstream returned an HTML error page."},
		{"oversized", "application/json", strings.Repeat("x", codexTicketErrorBodyLimit+1), "", "Upstream error response exceeded 16 KiB."},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &codexTicketFuncUpstream{do: func(req *http.Request) (*http.Response, error) {
				header := http.Header{}
				header.Set("Content-Type", test.contentType)
				header.Set(openAICodexTurnStateHeader, "response-state")
				header.Add("Set-Cookie", "__cfruid=response-cookie; HttpOnly")
				header.Add("Set-Cookie", "session=ordinary-cookie; HttpOnly")
				body := strings.ReplaceAll(test.response, "echoed-token", strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
				return &http.Response{StatusCode: http.StatusBadRequest, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			}}
			svc, account, history := challengeHarvestService(t, upstream)
			result, err := svc.runCodexTicketAttempt(context.Background(), account, "gpt-6-astra", "automatic")
			require.NoError(t, err)
			require.Equal(t, "miss", result.Outcome)
			require.Equal(t, "http_status", result.ReasonCode)
			require.Equal(t, http.StatusBadRequest, *result.HTTPStatus)
			require.True(t, result.HistoryRecorded)
			require.Len(t, history.attempts, 1)
			attempt := history.attempts[0]
			require.Equal(t, test.code, attempt.UpstreamErrorCode)
			require.Contains(t, attempt.UpstreamErrorMessage, test.message)
			for _, secret := range []string{"opaque", "user:private", "response-state", "response-cookie", "ordinary-cookie", "ignored", "private content"} {
				require.NotContains(t, attempt.UpstreamErrorMessage, secret)
			}
			require.NotContains(t, attempt.UpstreamErrorMessage, account.GetOpenAIAccessToken())
		})
	}
}

func TestCodexTicketSharedFingerprintHarvest(t *testing.T) {
	for _, test := range []struct {
		name          string
		predicted     string
		noCredentials bool
		outcome       string
		reason        string
	}{
		{name: "shared class accepted", predicted: "gpt-6-astra", outcome: "success"},
		{name: "unrelated class rejected", predicted: "gpt-6-sol", outcome: "miss", reason: "fingerprint_mismatch"},
		{name: "credentials still required", predicted: "gpt-6-astra", noCredentials: true, outcome: "miss", reason: "missing_credentials"},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, expected := referenceSampleText(t, test.predicted)
			upstream := &codexTicketFuncUpstream{do: func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, "gpt-6.1-sol", gjson.GetBytes(body, "model").String())
				response := challengeHarvestResponse(t, output)
				if test.noCredentials {
					response.Header.Del(openAICodexTurnStateHeader)
					response.Header.Del("Set-Cookie")
				}
				return response, nil
			}}
			svc, account, history := challengeHarvestService(t, upstream)
			svc.cfg.Gateway.OpenAICodexTicket.FailClosed = true
			require.True(t, svc.codexTicketSupportedModel("gpt-6.1-sol"))
			result, err := svc.runCodexTicketAttemptWithChallengeGenerator(context.Background(), account, "gpt-6.1-sol", "manual", func() (ModelTraceChallenge, error) {
				return ModelTraceChallenge{Prompt: "shared fingerprint challenge", ExpectedCount: expected}, nil
			})
			require.NoError(t, err)
			require.Equal(t, test.outcome, result.Outcome)
			require.Equal(t, test.reason, result.ReasonCode)
			require.Equal(t, test.predicted, result.FingerprintPredictedModel)
			require.Equal(t, test.predicted == "gpt-6-astra", *result.FingerprintMatched)
			require.Len(t, history.attempts, 1)
			require.Equal(t, "gpt-6.1-sol", history.attempts[0].Model)
			require.Equal(t, test.predicted, history.attempts[0].FingerprintPredictedModel)
			require.Nil(t, svc.lookupOpenAICodexTicket(account, "gpt-6-astra"))
			ticket := svc.lookupOpenAICodexTicket(account, "gpt-6.1-sol")
			if test.outcome != "success" {
				require.Nil(t, ticket)
				return
			}
			require.NotNil(t, ticket)
			require.Equal(t, "gpt-6.1-sol", ticket.Model)
			headers := http.Header{}
			require.NoError(t, svc.applyOpenAICodexTicket(context.Background(), account, "gpt-6.1-sol", headers))
			require.Equal(t, ticket.State, headers.Get(openAICodexTurnStateHeader))
			require.ErrorIs(t, svc.applyOpenAICodexTicket(context.Background(), account, "gpt-6-astra", http.Header{}), ErrOpenAICodexTicketUnavailable)
		})
	}
}

func TestCodexTicketGPT62GroupKeepsModelTicketsSeparate(t *testing.T) {
	var issued = map[string]string{
		modelTraceGPT62Sol:   "sol-state",
		modelTraceGPT62Astra: "astra-state",
	}
	ctx := context.Background()
	for _, requested := range []string{modelTraceGPT62Sol, modelTraceGPT62Astra} {
		t.Run(requested, func(t *testing.T) {
			other := modelTraceGPT62Astra
			if requested == modelTraceGPT62Astra {
				other = modelTraceGPT62Sol
			}
			output, expected := referenceSampleText(t, other)
			upstream := &codexTicketFuncUpstream{do: func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, requested, gjson.GetBytes(body, "model").String())
				response := challengeHarvestResponse(t, output)
				response.Header.Set(openAICodexTurnStateHeader, issued[requested])
				return response, nil
			}}
			svc, account, _ := challengeHarvestService(t, upstream)
			svc.cfg.Gateway.OpenAICodexTicket.FailClosed = true
			account.Extra = map[string]any{
				openAICodexTicketExtraKey(other): verifiedTicket(account, other, issued[other], ""),
			}
			require.True(t, svc.codexTicketSupportedModel(requested))
			result, err := svc.runCodexTicketAttemptWithChallengeGenerator(ctx, account, requested, "manual", func() (ModelTraceChallenge, error) {
				return ModelTraceChallenge{Prompt: "6.2 group challenge", ExpectedCount: expected}, nil
			})
			require.NoError(t, err)
			require.Equal(t, "success", result.Outcome)
			require.Equal(t, other, result.FingerprintPredictedModel)
			require.Equal(t, modelTraceGPT62Commit, result.FingerprintCommit)
			require.Equal(t, modelTraceGPT62Commit, svc.lookupOpenAICodexTicket(account, requested).FingerprintCommit)
			for model, state := range issued {
				headers := http.Header{}
				require.NoError(t, svc.applyOpenAICodexTicket(ctx, account, model, headers))
				require.Equal(t, state, headers.Get(openAICodexTurnStateHeader))
			}
		})
	}
}

func TestCodexTicketGPT63AstraHarvestAndExactVerification(t *testing.T) {
	ctx := context.Background()

	t.Run("matching gpt-6.3-astra output issues and injects ticket", func(t *testing.T) {
		output, expected := referenceSampleText(t, modelTraceGPT63Astra)
		upstream := &codexTicketFuncUpstream{do: func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, modelTraceGPT63Astra, gjson.GetBytes(body, "model").String())
			response := challengeHarvestResponse(t, output)
			response.Header.Set(openAICodexTurnStateHeader, "astra-63-state")
			return response, nil
		}}
		svc, account, _ := challengeHarvestService(t, upstream)
		svc.cfg.Gateway.OpenAICodexTicket.FailClosed = true
		require.True(t, svc.codexTicketSupportedModel(modelTraceGPT63Astra))

		result, err := svc.runCodexTicketAttemptWithChallengeGenerator(ctx, account, modelTraceGPT63Astra, "manual", func() (ModelTraceChallenge, error) {
			return ModelTraceChallenge{Prompt: "6.3 astra challenge", ExpectedCount: expected}, nil
		})
		require.NoError(t, err)
		require.Equal(t, "success", result.Outcome)
		require.Equal(t, modelTraceGPT63Astra, result.FingerprintPredictedModel)
		require.Equal(t, modelTraceGPT62Commit, result.FingerprintCommit)
		require.Equal(t, modelTraceGPT62Commit, svc.lookupOpenAICodexTicket(account, modelTraceGPT63Astra).FingerprintCommit)

		headers := http.Header{}
		require.NoError(t, svc.applyOpenAICodexTicket(ctx, account, modelTraceGPT63Astra, headers))
		require.Equal(t, "astra-63-state", headers.Get(openAICodexTurnStateHeader))
	})

	t.Run("degraded gpt-6.2-astra output is rejected for gpt-6.3-astra ticket", func(t *testing.T) {
		output, expected := referenceSampleText(t, modelTraceGPT62Astra)
		upstream := &codexTicketFuncUpstream{do: func(req *http.Request) (*http.Response, error) {
			response := challengeHarvestResponse(t, output)
			response.Header.Set(openAICodexTurnStateHeader, "degraded-state")
			return response, nil
		}}
		svc, account, _ := challengeHarvestService(t, upstream)
		svc.cfg.Gateway.OpenAICodexTicket.FailClosed = true

		result, err := svc.runCodexTicketAttemptWithChallengeGenerator(ctx, account, modelTraceGPT63Astra, "manual", func() (ModelTraceChallenge, error) {
			return ModelTraceChallenge{Prompt: "6.3 astra degraded challenge", ExpectedCount: expected}, nil
		})
		require.NoError(t, err)
		require.Equal(t, "miss", result.Outcome)
		require.Equal(t, "fingerprint_mismatch", result.ReasonCode)
		require.Equal(t, modelTraceGPT62Astra, result.FingerprintPredictedModel)
		require.Equal(t, modelTraceGPT62Commit, result.FingerprintCommit)
		require.Nil(t, svc.lookupOpenAICodexTicket(account, modelTraceGPT63Astra))
	})
}
