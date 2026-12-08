package service

import (
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/antigravity"
)

const (
	antigravitySubscriptionAbnormal = "abnormal"

	// IneligibleCategory 细粒度风控原因分类（对应 agy loadCodeAssist.ineligibleTiers[].reasonCode）。
	AntigravityIneligibleCategoryNetworkRestricted   = "network_restricted"
	AntigravityIneligibleCategoryLocationUnsupported = "location_unsupported"
	AntigravityIneligibleCategoryValidationRequired  = "validation_required"
	AntigravityIneligibleCategoryClientUnsupported   = "client_unsupported"
	AntigravityIneligibleCategoryAccountIneligible   = "account_ineligible"
)

// AntigravitySubscriptionResult 表示订阅检测后的规范化结果。
type AntigravitySubscriptionResult struct {
	PlanType             string
	SubscriptionStatus   string
	SubscriptionError    string
	IneligibleReasonCode string
	IneligibleCategory   string
}

// ClassifyAntigravityIneligibleReasonCode 将 loadCodeAssist.ineligibleTiers[].reasonCode 归类为可操作风控类别，
// 区分代理出口网络/地区问题（RESTRICTED_NETWORK / UNSUPPORTED_LOCATION）与账号本体异常。
func ClassifyAntigravityIneligibleReasonCode(reasonCode string) string {
	switch strings.ToUpper(strings.TrimSpace(reasonCode)) {
	case "RESTRICTED_NETWORK":
		return AntigravityIneligibleCategoryNetworkRestricted
	case "UNSUPPORTED_LOCATION", "UNKNOWN_LOCATION":
		return AntigravityIneligibleCategoryLocationUnsupported
	case "VALIDATION_REQUIRED":
		return AntigravityIneligibleCategoryValidationRequired
	case "UNSUPPORTED_CLIENT", "GOOGLE_TOS_NOT_SUPPORTED_BY_CLIENT":
		return AntigravityIneligibleCategoryClientUnsupported
	case "INELIGIBLE_ACCOUNT", "RESTRICTED_AGE", "NON_USER_ACCOUNT", "DASHER_USER", "BYOID_USER":
		return AntigravityIneligibleCategoryAccountIneligible
	default:
		if strings.TrimSpace(reasonCode) != "" {
			return AntigravityIneligibleCategoryAccountIneligible
		}
		return ""
	}
}

// NormalizeAntigravitySubscription 从 LoadCodeAssistResponse 提取 plan_type + 细粒度异常状态。
// 使用 GetTier()（返回 tier ID）+ TierIDToPlanType 映射。
func NormalizeAntigravitySubscription(resp *antigravity.LoadCodeAssistResponse) AntigravitySubscriptionResult {
	if resp == nil {
		return AntigravitySubscriptionResult{PlanType: "Free"}
	}
	tierID := resp.GetTier()
	planType := antigravity.TierIDToPlanType(tierID)
	if len(resp.IneligibleTiers) > 0 {
		if planType == "" || planType == "Free" {
			planType = "Abnormal"
		}
		result := AntigravitySubscriptionResult{
			PlanType:           planType,
			SubscriptionStatus: antigravitySubscriptionAbnormal,
		}
		if resp.IneligibleTiers[0] != nil {
			result.IneligibleReasonCode = strings.TrimSpace(resp.IneligibleTiers[0].ReasonCode)
			result.IneligibleCategory = ClassifyAntigravityIneligibleReasonCode(result.IneligibleReasonCode)
			result.SubscriptionError = strings.TrimSpace(resp.IneligibleTiers[0].ReasonMessage)
			if result.SubscriptionError == "" && result.IneligibleReasonCode != "" {
				result.SubscriptionError = result.IneligibleReasonCode
			}
		}
		return result
	}
	return AntigravitySubscriptionResult{
		PlanType: planType,
	}
}
