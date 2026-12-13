package service

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func referenceSampleText(t *testing.T, model string) (string, int) {
	t.Helper()
	path := "testdata/modeltrace_gpt_reference.json"
	if usesModelTracePinnedGPT6Bank(model) {
		path = "testdata/modeltrace_gpt62_reference.json"
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var samples []struct {
		Model         string `json:"model"`
		ExpectedCount int    `json:"expected_count"`
		Text          string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(raw, &samples))
	for _, sample := range samples {
		if sample.Model == model {
			return sample.Text, sample.ExpectedCount
		}
	}
	t.Fatalf("no reference sample for %s", model)
	return "", 0
}

func TestModelTraceDiagnosticModelsAddFingerprintlessCatalogModel(t *testing.T) {
	bankModels, err := ModelTraceGPTModels()
	require.NoError(t, err)
	require.NotContains(t, bankModels, "gpt-6.1-sol", "the bundled bank has no 6.1-sol class")

	diagnostic, err := ModelTraceDiagnosticModels()
	require.NoError(t, err)
	require.Contains(t, diagnostic, "gpt-6.1-sol")
	require.Contains(t, diagnostic, modelTraceGPT62Astra)
	require.Contains(t, diagnostic, modelTraceGPT62Sol)
	require.Contains(t, diagnostic, modelTraceGPT63Astra)
	require.Len(t, diagnostic, len(bankModels)+4, "extra models must not duplicate bank classes")
	for _, model := range bankModels {
		require.Contains(t, diagnostic, model)
	}
	require.Empty(t, duplicateValues(diagnostic))
}

func TestEvaluateCodexGPT62DiagnosticUsesGroupAndPinnedBank(t *testing.T) {
	legacyBank, err := parseModelTraceBank(embeddedModelTraceBank)
	require.NoError(t, err)
	previous := modelTraceActive.Swap(&modelTraceVersion{bank: legacyBank, commit: "refreshed-legacy"})
	t.Cleanup(func() { modelTraceActive.Store(previous) })

	models, err := ModelTraceTicketModels()
	require.NoError(t, err)
	require.Subset(t, models, []string{modelTraceGPT62Astra, modelTraceGPT62Sol, modelTraceGPT63Astra})
	for _, requested := range []string{modelTraceGPT62Astra, modelTraceGPT62Sol} {
		for _, actual := range []string{modelTraceGPT62Astra, modelTraceGPT62Sol, "gpt-5.6-sol"} {
			t.Run(requested+"/"+actual, func(t *testing.T) {
				output, count := referenceSampleText(t, actual)
				verdict := EvaluateCodexDiagnostic(requested, output, ModelTraceChallenge{ExpectedCount: count})
				require.Equal(t, modelTraceGPT62Commit, verdict.FingerprintCommit)
				if isModelTraceGPT62Group(actual) {
					require.Equal(t, actual, verdict.PredictedModel)
					require.Equal(t, "normal", verdict.Status)
					require.Equal(t, "shared_fingerprint_match", verdict.Reason)
				} else {
					require.False(t, isModelTraceGPT62Group(verdict.PredictedModel))
					require.Equal(t, "degraded", verdict.Status)
					require.Equal(t, "fingerprint_mismatch", verdict.Reason)
				}
			})
		}
	}
}

func TestEvaluateCodexGPT63DiagnosticUsesExactClassAndPinnedBank(t *testing.T) {
	legacyBank, err := parseModelTraceBank(embeddedModelTraceBank)
	require.NoError(t, err)
	previous := modelTraceActive.Swap(&modelTraceVersion{bank: legacyBank, commit: "refreshed-legacy"})
	t.Cleanup(func() { modelTraceActive.Store(previous) })

	for _, actual := range []string{modelTraceGPT63Astra, modelTraceGPT62Astra, modelTraceGPT62Sol, "gpt-5.6-sol"} {
		t.Run(actual, func(t *testing.T) {
			output, count := referenceSampleText(t, actual)
			verdict := EvaluateCodexDiagnostic(modelTraceGPT63Astra, output, ModelTraceChallenge{ExpectedCount: count})
			require.Equal(t, modelTraceGPT62Commit, verdict.FingerprintCommit)
			if actual == modelTraceGPT63Astra {
				require.Equal(t, modelTraceGPT63Astra, verdict.PredictedModel)
				require.Equal(t, "normal", verdict.Status)
				require.Empty(t, verdict.Reason)
			} else {
				require.NotEqual(t, modelTraceGPT63Astra, verdict.PredictedModel)
				require.Equal(t, "degraded", verdict.Status)
				require.Equal(t, "fingerprint_mismatch", verdict.Reason)
			}
		})
	}
}

func duplicateValues(values []string) []string {
	seen := make(map[string]bool, len(values))
	var duplicates []string
	for _, value := range values {
		if seen[value] {
			duplicates = append(duplicates, value)
		}
		seen[value] = true
	}
	return duplicates
}

func TestEvaluateCodexDiagnosticVerdicts(t *testing.T) {
	text, expected := referenceSampleText(t, "gpt-6-sol")
	challenge := ModelTraceChallenge{Prompt: "reference", ExpectedCount: expected}

	t.Run("exact class match is normal", func(t *testing.T) {
		verdict := EvaluateCodexDiagnostic("gpt-6-sol", text, challenge)
		require.Equal(t, "normal", verdict.Status)
		require.Empty(t, verdict.Reason)
		require.Equal(t, "gpt-6-sol", verdict.PredictedModel)
		require.Greater(t, verdict.Probability, 0.0)
	})

	t.Run("shared astra fingerprint passes without changing predicted class", func(t *testing.T) {
		astraText, astraExpected := referenceSampleText(t, "gpt-6-astra")
		verdict := EvaluateCodexDiagnostic("gpt-6.1-sol", astraText, ModelTraceChallenge{ExpectedCount: astraExpected})
		require.Equal(t, "normal", verdict.Status)
		require.Equal(t, "shared_fingerprint_match", verdict.Reason)
		require.Equal(t, "gpt-6-astra", verdict.PredictedModel)
		require.Greater(t, verdict.Probability, 0.0)
	})

	t.Run("previous sol reference is outside the shared group", func(t *testing.T) {
		verdict := EvaluateCodexDiagnostic("gpt-6.1-sol", text, challenge)
		require.Equal(t, "degraded", verdict.Status)
		require.Equal(t, "fingerprint_mismatch", verdict.Reason)
		require.Equal(t, "gpt-6-sol", verdict.PredictedModel)
	})

	t.Run("any other class is degraded", func(t *testing.T) {
		verdict := EvaluateCodexDiagnostic("gpt-5.6-luna", text, challenge)
		require.Equal(t, "degraded", verdict.Status)
		require.Equal(t, "fingerprint_mismatch", verdict.Reason)
		require.Equal(t, "gpt-6-sol", verdict.PredictedModel)
	})

	t.Run("truncated output fails instead of degrading", func(t *testing.T) {
		verdict := EvaluateCodexDiagnostic("gpt-6-sol", "1 2 3", challenge)
		require.Equal(t, "failed", verdict.Status)
		require.Equal(t, "insufficient_numbers", verdict.Reason)
		require.Equal(t, 3, verdict.ParsedCount)
		require.Empty(t, verdict.PredictedModel)
	})
}

func TestModelTraceSharedFingerprintPrefersIndependentClassAfterRefresh(t *testing.T) {
	bank, err := parseModelTraceBank(embeddedModelTraceBank)
	require.NoError(t, err)
	for index, model := range bank.Models {
		if model.ID == "gpt-6-sol" {
			bank.Models[index].ID = "gpt-6.1-sol"
			bank.Robust.ModelOrder[index] = "gpt-6.1-sol"
		}
	}
	previous := modelTraceActive.Load()
	t.Cleanup(func() { modelTraceActive.Store(previous) })
	modelTraceActive.Store(&modelTraceVersion{bank: bank, commit: "independent-class-test"})

	text, expected := referenceSampleText(t, "gpt-6-astra")
	verdict := EvaluateCodexDiagnostic("gpt-6.1-sol", text, ModelTraceChallenge{ExpectedCount: expected})
	require.Equal(t, "degraded", verdict.Status, "an independent class must disable the shared fallback")
	require.Equal(t, "gpt-6-astra", verdict.PredictedModel)

	text, expected = referenceSampleText(t, "gpt-6-sol")
	verdict = EvaluateCodexDiagnostic("gpt-6.1-sol", text, ModelTraceChallenge{ExpectedCount: expected})
	require.Equal(t, "normal", verdict.Status)
	require.Empty(t, verdict.Reason)
	require.Equal(t, "gpt-6.1-sol", verdict.PredictedModel)

	for _, list := range []func() ([]string, error){ModelTraceDiagnosticModels, ModelTraceTicketModels} {
		models, err := list()
		require.NoError(t, err)
		require.Contains(t, models, "gpt-6.1-sol")
		require.Empty(t, duplicateValues(models))
	}
}
