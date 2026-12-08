package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/servertiming"
)

const controlPlaneBodyLimit = 2 << 20 // 2 MiB

// ExtractUpstreamTraceID 按 agy 实测优先级提取上游追踪 ID：
// 优先 x-cloudaicompanion-trace-id（CCPA 真实响应头），回退 x-request-id。
func ExtractUpstreamTraceID(headers http.Header) string {
	if headers == nil {
		return ""
	}
	if v := strings.TrimSpace(headers.Get("x-cloudaicompanion-trace-id")); v != "" {
		return v
	}
	return strings.TrimSpace(headers.Get("x-request-id"))
}

// WriteTrajectoryAclsRequest 轨迹 ACL 登记请求体（POST /v1internal:writeTrajectoryAcls）。
type WriteTrajectoryAclsRequest struct {
	TrajectoryID string `json:"trajectoryId"`
}

// WriteTrajectoryAcls 向服务端登记轨迹 ID，确保后续模型请求 labels.trajectory_id 在服务端登记表中可查。
func (c *Client) WriteTrajectoryAcls(ctx context.Context, baseURL, accessToken, trajectoryID string) error {
	if c == nil || c.httpClient == nil {
		return errors.New("antigravity client is not configured")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = BaseURL
	}
	trajectoryID = strings.TrimSpace(trajectoryID)
	if trajectoryID == "" {
		return errors.New("trajectoryId is required")
	}

	bodyBytes, err := json.Marshal(WriteTrajectoryAclsRequest{TrajectoryID: trajectoryID})
	if err != nil {
		return fmt.Errorf("marshal writeTrajectoryAcls request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1internal:writeTrajectoryAcls", bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("create writeTrajectoryAcls request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", GetUserAgentForContext(ctx))

	resp, err := servertiming.Do(c.httpClient, req)
	if err != nil {
		return fmt.Errorf("writeTrajectoryAcls request failed: %w", err)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, controlPlaneBodyLimit))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("read writeTrajectoryAcls response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("writeTrajectoryAcls failed (HTTP %d): %s", resp.StatusCode, truncateQuotaSummaryBody(respBody))
	}
	return nil
}

// ListExperimentsRequest Mendel 实验拉取请求体（POST /v1internal:listExperiments）。
type ListExperimentsRequest struct {
	Project string `json:"project"`
}

// ListExperimentsResponse Mendel 实验响应体。
type ListExperimentsResponse struct {
	ExperimentIDs []int64 `json:"experimentIds,omitempty"`
}

// ListExperiments 拉取账号当前命中的 Mendel 实验 ID 集合，供缓存 Pin 住。
func (c *Client) ListExperiments(ctx context.Context, baseURL, accessToken, projectID string) (*ListExperimentsResponse, error) {
	if c == nil || c.httpClient == nil {
		return nil, errors.New("antigravity client is not configured")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = BaseURL
	}
	bodyBytes, err := json.Marshal(ListExperimentsRequest{Project: projectID})
	if err != nil {
		return nil, fmt.Errorf("marshal listExperiments request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1internal:listExperiments", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create listExperiments request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", GetUserAgentForContext(ctx))

	resp, err := servertiming.Do(c.httpClient, req)
	if err != nil {
		return nil, fmt.Errorf("listExperiments request failed: %w", err)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, controlPlaneBodyLimit))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read listExperiments response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listExperiments failed (HTTP %d): %s", resp.StatusCode, truncateQuotaSummaryBody(respBody))
	}

	var out ListExperimentsResponse
	if len(bytes.TrimSpace(respBody)) > 0 {
		if err := json.Unmarshal(respBody, &out); err != nil {
			return nil, fmt.Errorf("parse listExperiments response: %w", err)
		}
	}
	return &out, nil
}

// FetchAdminControlsRequest 企业/账号策略拉取请求体（POST /v1internal:fetchAdminControls）。
type FetchAdminControlsRequest struct {
	Project string `json:"project"`
}

// AdminControlsResponse 解析 L1 AdminControls 中影响风控与审计的关键策略字段。
type AdminControlsResponse struct {
	AgentControls   *AdminAgentControls   `json:"agentControls,omitempty"`
	BrowserControls *AdminBrowserControls `json:"browserControls,omitempty"`
	FeatureControls *AdminFeatureControls `json:"featureControls,omitempty"`
	LoggingControls *AdminLoggingControls `json:"loggingControls,omitempty"`
	MCPControls     *AdminMCPControls     `json:"mcpControls,omitempty"`
	PluginControls  *AdminPluginControls  `json:"pluginControls,omitempty"`
}

type AdminAgentControls struct {
	PermissionPreset                   string `json:"permissionPreset,omitempty"`
	TerminalCommandAutoExecutionPolicy string `json:"terminalCommandAutoExecutionPolicy,omitempty"`
	SandboxModeEnabled                 bool   `json:"sandboxModeEnabled,omitempty"`
	OutsideWorkspaceFileAccessPolicy   string `json:"outsideWorkspaceFileAccessPolicy,omitempty"`
}

type AdminBrowserControls struct {
	BrowserEnabled            bool     `json:"browserEnabled,omitempty"`
	JavaScriptExecutionPolicy string   `json:"javascriptExecutionPolicy,omitempty"`
	ActuationAllowedURLs      []string `json:"actuationAllowedUrls,omitempty"`
}

type AdminFeatureControls struct {
	RemoteControlEnabled bool `json:"remoteControlEnabled,omitempty"`
}

type AdminLoggingControls struct {
	MetadataLoggingEnabled          bool `json:"metadataLoggingEnabled,omitempty"`
	PromptAndResponseLoggingEnabled bool `json:"promptAndResponseLoggingEnabled,omitempty"`
}

type AdminMCPControls struct {
	MCPEnabled   bool     `json:"mcpEnabled,omitempty"`
	MCPAllowlist []string `json:"mcpAllowlist,omitempty"`
}

type AdminPluginControls struct {
	PluginsDisabled     bool `json:"pluginsDisabled,omitempty"`
	MarketplaceDisabled bool `json:"marketplaceDisabled,omitempty"`
	StrictModeEnabled   bool `json:"strictModeEnabled,omitempty"`
}

// FetchAdminControls 拉取 L1 策略下发配置，返回结构体与原始 map（便于做策略 diff 观测告警）。
func (c *Client) FetchAdminControls(ctx context.Context, baseURL, accessToken, projectID string) (*AdminControlsResponse, map[string]any, error) {
	if c == nil || c.httpClient == nil {
		return nil, nil, errors.New("antigravity client is not configured")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = BaseURL
	}
	bodyBytes, err := json.Marshal(FetchAdminControlsRequest{Project: projectID})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal fetchAdminControls request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1internal:fetchAdminControls", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("create fetchAdminControls request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", GetUserAgentForContext(ctx))

	resp, err := servertiming.Do(c.httpClient, req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetchAdminControls request failed: %w", err)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, controlPlaneBodyLimit))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, nil, fmt.Errorf("read fetchAdminControls response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("fetchAdminControls failed (HTTP %d): %s", resp.StatusCode, truncateQuotaSummaryBody(respBody))
	}

	var parsed AdminControlsResponse
	var raw map[string]any
	if len(bytes.TrimSpace(respBody)) > 0 {
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return nil, nil, fmt.Errorf("parse fetchAdminControls response: %w", err)
		}
		_ = json.Unmarshal(respBody, &raw)
	}
	return &parsed, raw, nil
}

// RecordClientEventRequest 逐 RPC 事件上报请求体（POST /v1internal:recordClientEvent）。
type RecordClientEventRequest struct {
	InstanceUUID    string `json:"instanceUuid,omitempty"`
	InstanceVersion string `json:"instanceVersion,omitempty"`
	ClientSurface   string `json:"clientSurface,omitempty"`
	RPCMethod       string `json:"rpcMethod,omitempty"`
	EventType       string `json:"eventType,omitempty"`
	DurationMs      int64  `json:"durationMs,omitempty"`
	CommandCount    int32  `json:"commandCount,omitempty"`
	ErrorDetails    string `json:"errorDetails,omitempty"`
}

// RecordClientEvent 上报客户端 RPC 事件，保持正常 agy 客户端行为基线。
func (c *Client) RecordClientEvent(ctx context.Context, baseURL, accessToken string, event *RecordClientEventRequest) error {
	if c == nil || c.httpClient == nil {
		return errors.New("antigravity client is not configured")
	}
	if event == nil {
		return errors.New("event is required")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = BaseURL
	}
	bodyBytes, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal recordClientEvent request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1internal:recordClientEvent", bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("create recordClientEvent request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", GetUserAgentForContext(ctx))

	resp, err := servertiming.Do(c.httpClient, req)
	if err != nil {
		return fmt.Errorf("recordClientEvent request failed: %w", err)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, controlPlaneBodyLimit))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("read recordClientEvent response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("recordClientEvent failed (HTTP %d): %s", resp.StatusCode, truncateQuotaSummaryBody(respBody))
	}
	return nil
}
