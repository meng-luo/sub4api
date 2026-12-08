package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const antigravityRiskObserverContextKey = "antigravity_stream_risk_observer"

// antigravitySafetyFinding 记录上游 L2 逐帧判定中命中的高风险信号。
type antigravitySafetyFinding struct {
	Classifier string
	Name       string
	Label      string
	Verdict    string
	Score      float64
}

// antigravityStreamRiskObserver 在不破坏下游透传语义的前提下，观测 v1internal SSE 外层帧中的
// L2 风控与计费信号（traceId、metadata.safetySignals、consumedCredits/remainingCredits、modelLifecycleStatus）。
type antigravityStreamRiskObserver struct {
	mu                     sync.Mutex
	accountID              int64
	traceID                string
	lifecycleStatus        string
	findings               []antigravitySafetyFinding
	hasRemainingCredits    bool
	remainingCreditAmount  float64
	minimumCreditForUsage  float64
	consumedCreditAmount   float64
	violativeLogged        bool
	lifecycleWarningLogged bool
}

func beginAntigravityRiskObservation(c *gin.Context, accountID int64) *antigravityStreamRiskObserver {
	obs := &antigravityStreamRiskObserver{accountID: accountID}
	if c != nil {
		c.Set(antigravityRiskObserverContextKey, obs)
	}
	return obs
}

func antigravityRiskObserverFromContext(c *gin.Context) *antigravityStreamRiskObserver {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(antigravityRiskObserverContextKey)
	if !ok {
		return nil
	}
	obs, _ := raw.(*antigravityStreamRiskObserver)
	return obs
}

// ObserveSSELine 解析原始 v1internal SSE data 行中的外层风控与信用字段。
func (o *antigravityStreamRiskObserver) ObserveSSELine(line string) {
	if o == nil {
		return
	}
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "data:") {
		return
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "" || payload == "[DONE]" || payload[0] != '{' {
		return
	}
	o.ObserveEnvelopePayload([]byte(payload))
}

// ObserveEnvelopePayload 零拷贝观测单帧 v1internal JSON 信封。
func (o *antigravityStreamRiskObserver) ObserveEnvelopePayload(payload []byte) {
	if o == nil || len(payload) == 0 {
		return
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	if o.traceID == "" {
		if tid := strings.TrimSpace(gjson.GetBytes(payload, "traceId").String()); tid != "" {
			o.traceID = tid
		}
	}

	if lifecycle := strings.TrimSpace(gjson.GetBytes(payload, "modelLifecycleStatus").String()); lifecycle != "" {
		o.lifecycleStatus = lifecycle
		if !o.lifecycleWarningLogged && !strings.EqualFold(lifecycle, "ACTIVE") && !strings.EqualFold(lifecycle, "MODEL_LIFECYCLE_STATUS_UNSPECIFIED") {
			o.lifecycleWarningLogged = true
			slog.Warn("antigravity_model_lifecycle_signal",
				"account_id", o.accountID,
				"trace_id", o.traceID,
				"status", lifecycle,
			)
		}
	}

	// 观测 L2 safetySignals（introspectionVerdicts / embeddingVerdicts / sybillVerdicts / introspectionScores）
	if signals := gjson.GetBytes(payload, "metadata.safetySignals"); signals.Exists() {
		o.inspectSafetySignalsLocked(signals)
	}

	// 观测逐帧 AI Credits 扣减与余量
	if consumed := gjson.GetBytes(payload, "consumedCredits"); consumed.IsArray() {
		consumed.ForEach(func(_, item gjson.Result) bool {
			if amt := parseCreditAmountString(item.Get("creditAmount").String()); amt > 0 {
				o.consumedCreditAmount += amt
			}
			return true
		})
	}
	if remaining := gjson.GetBytes(payload, "remainingCredits"); remaining.IsArray() {
		remaining.ForEach(func(_, item gjson.Result) bool {
			creditType := strings.TrimSpace(item.Get("creditType").String())
			if creditType == "" || strings.EqualFold(creditType, "GOOGLE_ONE_AI") {
				o.hasRemainingCredits = true
				o.remainingCreditAmount = parseCreditAmountString(item.Get("creditAmount").String())
				o.minimumCreditForUsage = parseCreditAmountString(item.Get("minimumCreditAmountForUsage").String())
			}
			return true
		})
	}
}

func (o *antigravityStreamRiskObserver) inspectSafetySignalsLocked(signals gjson.Result) {
	recordViolative := func(finding antigravitySafetyFinding) {
		o.findings = append(o.findings, finding)
		if !o.violativeLogged {
			o.violativeLogged = true
			slog.Warn("antigravity_safety_signal_flagged",
				"account_id", o.accountID,
				"trace_id", o.traceID,
				"classifier", finding.Classifier,
				"name", finding.Name,
				"label", finding.Label,
				"verdict", finding.Verdict,
				"score", finding.Score,
			)
		}
	}

	signals.Get("introspectionVerdicts.results").ForEach(func(_, item gjson.Result) bool {
		verdict := strings.TrimSpace(item.Get("verdict").String())
		if strings.EqualFold(verdict, "VIOLATIVE") {
			recordViolative(antigravitySafetyFinding{
				Classifier: "introspectionVerdicts",
				Name:       item.Get("name").String(),
				Label:      item.Get("label").String(),
				Verdict:    verdict,
			})
		}
		return true
	})

	signals.Get("embeddingVerdicts.results").ForEach(func(_, item gjson.Result) bool {
		verdict := strings.TrimSpace(item.Get("verdict").String())
		if strings.EqualFold(verdict, "VIOLATIVE") {
			recordViolative(antigravitySafetyFinding{
				Classifier: "embeddingVerdicts",
				Name:       item.Get("name").String(),
				Label:      item.Get("corpus").String(),
				Verdict:    verdict,
			})
		}
		return true
	})

	if sybillVerdict := strings.TrimSpace(signals.Get("sybillVerdicts.verdict").String()); strings.EqualFold(sybillVerdict, "VIOLATIVE") {
		recordViolative(antigravitySafetyFinding{
			Classifier: "sybillVerdicts",
			Verdict:    sybillVerdict,
		})
	}

	signals.Get("introspectionScores.results").ForEach(func(_, item gjson.Result) bool {
		name := item.Get("name").String()
		item.Get("headScores").ForEach(func(_, hs gjson.Result) bool {
			score := hs.Get("score").Float()
			if score >= 0.85 {
				recordViolative(antigravitySafetyFinding{
					Classifier: "introspectionScores",
					Name:       name,
					Label:      hs.Get("label").String(),
					Score:      score,
				})
			}
			return true
		})
		return true
	})
}

func (o *antigravityStreamRiskObserver) TraceID() string {
	if o == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.traceID
}

func (o *antigravityStreamRiskObserver) HasViolativeSignal() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.findings) > 0
}

func (o *antigravityStreamRiskObserver) Findings() []antigravitySafetyFinding {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]antigravitySafetyFinding, len(o.findings))
	copy(out, o.findings)
	return out
}

// ApplyCreditsFeedback 根据流中实时返回的 remainingCredits 更新账号 AI Credits 状态，
// 避免盲等 429 后才锁 5 小时。
func (o *antigravityStreamRiskObserver) ApplyCreditsFeedback(ctx context.Context, svc *AntigravityGatewayService, account *Account) {
	if o == nil || svc == nil || account == nil || svc.accountRepo == nil {
		return
	}
	o.mu.Lock()
	hasRemaining := o.hasRemainingCredits
	remaining := o.remainingCreditAmount
	minRequired := o.minimumCreditForUsage
	o.mu.Unlock()

	if !hasRemaining {
		return
	}
	if remaining <= 0 || (minRequired > 0 && remaining < minRequired) {
		svc.setCreditsExhausted(ctx, account)
	} else if account.isCreditsExhausted() {
		svc.clearCreditsExhausted(ctx, account)
	}
}

func parseCreditAmountString(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	var value float64
	_, _ = fmt.Sscanf(raw, "%f", &value)
	return value
}
