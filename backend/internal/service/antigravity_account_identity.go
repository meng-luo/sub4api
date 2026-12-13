package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/antigravity"
	"github.com/google/uuid"
)

const (
	antigravityFingerprintSeedExtraKey = "antigravity_fingerprint_seed"
	antigravityOSTypeExtraKey          = "antigravity_os_type"
	antigravityArchExtraKey            = "antigravity_arch"
	antigravityAuthMethodExtraKey      = "antigravity_auth_method"
	antigravityRegionCodeExtraKey      = "antigravity_region_code"

	antigravityTrajectoryTTL        = time.Hour
	antigravityTrajectoryMaxEntries = 4096

	antigravityExperimentsPinTTL = time.Hour
	antigravityControlRPCTimeout = 2 * time.Second
)

// antigravityAccountIdentity 描述单账号持久化的设备与 CLI 客户端画像，
// 保证同账号跨会话使用稳定指纹、多账号之间严格隔离，避免 installation_id / instance_uuid 碰撞关联。
type antigravityAccountIdentity struct {
	Namespace      string
	InstallationID string // UUIDv4（每账号隔离）
	InstanceUUID   string // UUIDv4（recordClientEvent 用）
	OSType         string
	Arch           string
	AuthMethod     string
}

type antigravityPlatformTuple struct {
	osType string
	arch   string
}

var antigravityPlatformPool = []antigravityPlatformTuple{
	{osType: "darwin", arch: "arm64"},
	{osType: "darwin", arch: "arm64"},
	{osType: "linux", arch: "amd64"},
	{osType: "windows", arch: "amd64"},
	{osType: "darwin", arch: "amd64"},
}

func antigravityAccountIdentityNamespace(account *Account) string {
	if account == nil {
		return ""
	}
	if seed := strings.TrimSpace(account.GetExtraString(antigravityFingerprintSeedExtraKey)); seed != "" {
		return "seed:" + seed
	}
	if email := strings.ToLower(strings.TrimSpace(account.GetCredential("email"))); email != "" {
		if project := strings.TrimSpace(account.GetCredential("project_id")); project != "" {
			return "email:" + email + ":project:" + project
		}
		return "email:" + email
	}
	if refreshToken := strings.TrimSpace(account.GetCredential("refresh_token")); refreshToken != "" {
		sum := sha256.Sum256([]byte("antigravity:rt:" + refreshToken))
		return fmt.Sprintf("rt:%x", sum[:16])
	}
	if project := strings.TrimSpace(account.GetCredential("project_id")); project != "" {
		return "project:" + project
	}
	if account.ID > 0 {
		return fmt.Sprintf("id:%d", account.ID)
	}
	return ""
}

func deriveAntigravityUUIDv4(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	u, err := uuid.FromBytes(b[:])
	if err != nil {
		return uuid.New().String()
	}
	return u.String()
}

func resolveAntigravityAccountIdentity(account *Account) antigravityAccountIdentity {
	ns := antigravityAccountIdentityNamespace(account)
	if ns == "" {
		return antigravityAccountIdentity{
			OSType:     antigravity.DefaultUserAgentOSType,
			Arch:       antigravity.DefaultUserAgentArch,
			AuthMethod: antigravity.DefaultUserAgentAuthMethod,
		}
	}

	sum := sha256.Sum256([]byte("antigravity:platform:" + ns))
	idx := int(binary.BigEndian.Uint32(sum[:4])) % len(antigravityPlatformPool)
	chosen := antigravityPlatformPool[idx]

	osType := chosen.osType
	arch := chosen.arch
	authMethod := antigravity.DefaultUserAgentAuthMethod

	if account != nil {
		if v := strings.TrimSpace(account.GetExtraString(antigravityOSTypeExtraKey)); v != "" {
			osType = v
		}
		if v := strings.TrimSpace(account.GetExtraString(antigravityArchExtraKey)); v != "" {
			arch = v
		}
		if v := strings.TrimSpace(account.GetExtraString(antigravityAuthMethodExtraKey)); v != "" {
			authMethod = v
		} else if plan := strings.ToLower(strings.TrimSpace(account.GetCredential("plan_type"))); strings.Contains(plan, "enterprise") || strings.Contains(plan, "business") {
			authMethod = "business"
		}
	}

	return antigravityAccountIdentity{
		Namespace:      ns,
		InstallationID: deriveAntigravityUUIDv4("antigravity:installation_id:" + ns),
		InstanceUUID:   deriveAntigravityUUIDv4("antigravity:instance_uuid:" + ns),
		OSType:         osType,
		Arch:           arch,
		AuthMethod:     authMethod,
	}
}

// withAntigravityAccountContext 将账号级 User-Agent 画像注入 context，
// 确保流式生成、控制面 RPC、额度拉取均使用该账号一致的 CLI 指纹。
func withAntigravityAccountContext(ctx context.Context, account *Account) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if account == nil {
		return ctx
	}
	id := resolveAntigravityAccountIdentity(account)
	return antigravity.WithUserAgentProfile(ctx, antigravity.UserAgentProfile{
		OSType:               id.OSType,
		Arch:                 id.Arch,
		CL:                   antigravity.DefaultUserAgentCL,
		AuthMethod:           id.AuthMethod,
		DataCollectionOptOut: account.getExtraString("privacy_mode") == AntigravityPrivacySet,
	})
}

// ── Per-(Account, Session) 轨迹状态管理 ──────────────────────────────────────────

type antigravityTrajectoryEntry struct {
	mu            sync.Mutex
	cascadeID     string
	rootCascadeID string
	trajectoryID  string
	sessionID     string
	nextStep      int
	aclRegistered bool
	lastUsed      time.Time
}

type antigravityTrajectoryStore struct {
	mu      sync.Mutex
	entries map[string]*antigravityTrajectoryEntry
}

var defaultAntigravityTrajectoryStore = &antigravityTrajectoryStore{
	entries: make(map[string]*antigravityTrajectoryEntry),
}

// acquireTurn 为指定 (account, sessionSeed) 分配连续的轨迹元数据（同账号同会话共享 cascade/trajectory/sessionId 且 step 递增；
// 不同账号即使收到同一 sessionSeed 也会严格隔离，不会发生跨号 trajectory_id 碰撞）。
func (st *antigravityTrajectoryStore) acquireTurn(account *Account, sessionSeed, modelEnum string) (*antigravityTrajectoryEntry, antigravity.RequestEnvelopeMeta) {
	now := time.Now()
	ns := antigravityAccountIdentityNamespace(account)
	trimmedSeed := strings.TrimSpace(sessionSeed)
	if trimmedSeed == "" {
		trimmedSeed = uuid.New().String()
	}
	key := ns + "|" + trimmedSeed

	st.mu.Lock()
	entry, ok := st.entries[key]
	if ok && now.Sub(entry.lastUsed) > antigravityTrajectoryTTL {
		delete(st.entries, key)
		ok = false
	}
	if !ok {
		if len(st.entries) >= antigravityTrajectoryMaxEntries {
			st.evictOldestLocked(now)
		}
		trajSeed := "antigravity:trajectory:" + key + ":" + fmt.Sprintf("%d", now.UnixNano())
		cascadeID := deriveAntigravityUUIDv4("cascade:" + trajSeed)
		trajectoryID := deriveAntigravityUUIDv4("trajectory:" + trajSeed)
		entry = &antigravityTrajectoryEntry{
			cascadeID:     cascadeID,
			rootCascadeID: cascadeID,
			trajectoryID:  trajectoryID,
			sessionID:     antigravity.DeriveUint64SessionID(key),
			nextStep:      0,
			lastUsed:      now,
		}
		st.entries[key] = entry
	}
	st.mu.Unlock()

	entry.mu.Lock()
	step := entry.nextStep
	entry.nextStep++
	entry.lastUsed = now
	meta := antigravity.RequestEnvelopeMeta{
		CascadeID:     entry.cascadeID,
		RootCascadeID: entry.rootCascadeID,
		TrajectoryID:  entry.trajectoryID,
		SessionID:     entry.sessionID,
		StepIndex:     step,
		ModelEnum:     modelEnum,
		TimestampMs:   now.UnixMilli(),
	}
	entry.mu.Unlock()

	return entry, meta
}

func (st *antigravityTrajectoryStore) evictOldestLocked(now time.Time) {
	for k, e := range st.entries {
		if now.Sub(e.lastUsed) > antigravityTrajectoryTTL {
			delete(st.entries, k)
		}
	}
	if len(st.entries) < antigravityTrajectoryMaxEntries {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	for k, e := range st.entries {
		if oldestKey == "" || e.lastUsed.Before(oldestTime) {
			oldestKey = k
			oldestTime = e.lastUsed
		}
	}
	if oldestKey != "" {
		delete(st.entries, oldestKey)
	}
}

// ── Per-Account 模型目录缓存（用于 labels.model_enum / modelLifecycleStatus） ──────

type antigravityModelCatalogEntry struct {
	ModelEnum       string
	MaxOutputTokens int
	LifecycleStatus string
}

type antigravityModelCatalogCache struct {
	mu      sync.RWMutex
	byAcct  map[string]map[string]antigravityModelCatalogEntry
	updated map[string]time.Time
}

var defaultAntigravityModelCatalog = &antigravityModelCatalogCache{
	byAcct:  make(map[string]map[string]antigravityModelCatalogEntry),
	updated: make(map[string]time.Time),
}

func (c *antigravityModelCatalogCache) Record(account *Account, resp *antigravity.FetchAvailableModelsResponse) {
	if account == nil || resp == nil || len(resp.Models) == 0 {
		return
	}
	ns := antigravityAccountIdentityNamespace(account)
	if ns == "" {
		return
	}
	entries := make(map[string]antigravityModelCatalogEntry, len(resp.Models))
	for modelID, info := range resp.Models {
		entry := antigravityModelCatalogEntry{
			ModelEnum:       strings.TrimSpace(info.Model),
			LifecycleStatus: strings.TrimSpace(info.ModelLifecycleStatus),
		}
		if info.MaxOutputTokens != nil {
			entry.MaxOutputTokens = *info.MaxOutputTokens
		}
		entries[strings.ToLower(strings.TrimSpace(modelID))] = entry
	}
	c.mu.Lock()
	c.byAcct[ns] = entries
	c.updated[ns] = time.Now()
	c.mu.Unlock()
}

func (c *antigravityModelCatalogCache) LookupModelEnum(account *Account, modelID string) string {
	if account == nil || strings.TrimSpace(modelID) == "" {
		return ""
	}
	ns := antigravityAccountIdentityNamespace(account)
	if ns == "" {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(modelID))
	c.mu.RLock()
	models := c.byAcct[ns]
	entry, ok := models[key]
	c.mu.RUnlock()
	if !ok {
		return ""
	}
	return entry.ModelEnum
}

// ── L1 策略 Pin 与 Diff 观测器（listExperiments + fetchAdminControls） ──────────

type antigravityL1PolicySnapshot struct {
	ExperimentIDs     []int64
	ExperimentsAt     time.Time
	AdminControlsHash string
	AdminControlsJSON string
	AdminControlsAt   time.Time
}

type antigravityL1PolicyStore struct {
	mu      sync.Mutex
	byAcct  map[string]*antigravityL1PolicySnapshot
}

var defaultAntigravityL1PolicyStore = &antigravityL1PolicyStore{
	byAcct: make(map[string]*antigravityL1PolicySnapshot),
}

// shouldFetchExperiments 遵循 dynamic-risk-control.md §7.1：
// listExperiments 按账号缓存 Pin 住至少 1h，避免频繁重拉导致实验组抖动。
func (s *antigravityL1PolicyStore) shouldFetchExperiments(ns string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, ok := s.byAcct[ns]
	if !ok || snap.ExperimentsAt.IsZero() {
		return true
	}
	return now.Sub(snap.ExperimentsAt) >= antigravityExperimentsPinTTL
}

func (s *antigravityL1PolicyStore) recordExperiments(ns string, ids []int64, now time.Time) {
	sorted := append([]int64(nil), ids...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	s.mu.Lock()
	snap := s.byAcct[ns]
	if snap == nil {
		snap = &antigravityL1PolicySnapshot{}
		s.byAcct[ns] = snap
	}
	snap.ExperimentIDs = sorted
	snap.ExperimentsAt = now
	s.mu.Unlock()
}

// recordAdminControlsAndDiff 记录最新 AdminControls 策略并与上次快照做确定性 diff，
// 返回 (changed, previousJSON, currentJSON)。
func (s *antigravityL1PolicyStore) recordAdminControlsAndDiff(ns string, raw map[string]any, now time.Time) (bool, string, string) {
	canonical, err := json.Marshal(raw)
	if err != nil {
		return false, "", ""
	}
	curJSON := string(canonical)
	sum := sha256.Sum256(canonical)
	curHash := fmt.Sprintf("%x", sum[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.byAcct[ns]
	if snap == nil {
		snap = &antigravityL1PolicySnapshot{}
		s.byAcct[ns] = snap
	}
	prevHash := snap.AdminControlsHash
	prevJSON := snap.AdminControlsJSON
	snap.AdminControlsHash = curHash
	snap.AdminControlsJSON = curJSON
	snap.AdminControlsAt = now
	if prevHash != "" && prevHash != curHash {
		return true, prevJSON, curJSON
	}
	return false, prevJSON, curJSON
}

// syncAntigravityL1Policies 在账号/额度刷新周期同步 L1 策略（Pin 实验 + 观测 AdminControls diff）。
// 非关键路径，失败仅记日志，绝不阻塞主流程。
func syncAntigravityL1Policies(ctx context.Context, client *antigravity.Client, account *Account, baseURL, accessToken, projectID string) {
	if client == nil || account == nil || strings.TrimSpace(accessToken) == "" {
		return
	}
	ns := antigravityAccountIdentityNamespace(account)
	if ns == "" {
		return
	}
	now := time.Now()
	if strings.TrimSpace(projectID) == "" {
		projectID = antigravity.ConsumerDefaultProject
	}
	acctCtx := withAntigravityAccountContext(ctx, account)

	if defaultAntigravityL1PolicyStore.shouldFetchExperiments(ns, now) {
		expCtx, cancel := context.WithTimeout(acctCtx, antigravityControlRPCTimeout)
		expResp, err := client.ListExperiments(expCtx, baseURL, accessToken, projectID)
		cancel()
		if err != nil {
			slog.Debug("antigravity_list_experiments_failed", "account_id", account.ID, "error", err)
		} else if expResp != nil {
			defaultAntigravityL1PolicyStore.recordExperiments(ns, expResp.ExperimentIDs, now)
		}
	}

	adminCtx, cancel := context.WithTimeout(acctCtx, antigravityControlRPCTimeout)
	adminResp, adminRaw, err := client.FetchAdminControls(adminCtx, baseURL, accessToken, projectID)
	cancel()
	if err != nil {
		slog.Debug("antigravity_fetch_admin_controls_failed", "account_id", account.ID, "error", err)
		return
	}
	if adminRaw != nil {
		if changed, prev, cur := defaultAntigravityL1PolicyStore.recordAdminControlsAndDiff(ns, adminRaw, now); changed {
			slog.Warn("antigravity_admin_controls_changed",
				"account_id", account.ID,
				"account_name", account.Name,
				"previous", prev,
				"current", cur,
			)
		}
	}
	if adminResp != nil && adminResp.LoggingControls != nil && adminResp.LoggingControls.PromptAndResponseLoggingEnabled {
		slog.Warn("antigravity_admin_prompt_logging_enabled",
			"account_id", account.ID,
			"account_name", account.Name,
		)
	}
	if adminResp != nil && adminResp.SecureModeEnabled {
		slog.Warn("antigravity_admin_secure_mode_enabled",
			"account_id", account.ID,
			"account_name", account.Name,
		)
	}
}

// ── Gateway 控制面钩子（writeTrajectoryAcls & recordClientEvent） ──────────────

// antigravityControlClient 可注入的轻量控制面接口（默认使用 antigravity.NewClient）。
type antigravityControlClient interface {
	WriteTrajectoryAcls(ctx context.Context, baseURL, accessToken, trajectoryID string) error
	RecordClientEvent(ctx context.Context, baseURL, accessToken string, event *antigravity.RecordClientEventRequest) error
}

func (s *AntigravityGatewayService) newAntigravityControlClient(proxyURL string) (antigravityControlClient, error) {
	if s != nil && s.controlClientFactory != nil {
		return s.controlClientFactory(proxyURL)
	}
	return antigravity.NewClient(proxyURL)
}

func (s *AntigravityGatewayService) isTrajectoryACLEnabled() bool {
	return s != nil && s.settingService != nil && s.settingService.cfg != nil &&
		s.settingService.cfg.Gateway.AntigravityTrajectoryACLEnabled
}

func (s *AntigravityGatewayService) isClientEventReportingEnabled() bool {
	return s != nil && s.settingService != nil && s.settingService.cfg != nil &&
		s.settingService.cfg.Gateway.AntigravityClientEventReporting
}

// ensureTrajectoryACLRegistered 在新轨迹首轮发送前调用 /v1internal:writeTrajectoryAcls 登记 trajectoryId，
// 保证服务端登记表与 labels.trajectory_id 1:1 对应；同一轨迹只登记一次，失败时 fail-open 不中断业务。
func (s *AntigravityGatewayService) ensureTrajectoryACLRegistered(
	ctx context.Context,
	account *Account,
	proxyURL, accessToken string,
	entry *antigravityTrajectoryEntry,
) {
	if entry == nil || !s.isTrajectoryACLEnabled() {
		return
	}
	entry.mu.Lock()
	if entry.aclRegistered {
		entry.mu.Unlock()
		return
	}
	trajectoryID := entry.trajectoryID
	entry.mu.Unlock()

	baseURL := resolveAntigravityForwardBaseURL(account)
	if baseURL == "" || strings.TrimSpace(trajectoryID) == "" {
		return
	}

	client, err := s.newAntigravityControlClient(proxyURL)
	if err != nil {
		slog.Debug("antigravity_trajectory_acl_client_error", "account_id", account.ID, "error", err)
		return
	}

	aclCtx, cancel := context.WithTimeout(withAntigravityAccountContext(ctx, account), antigravityControlRPCTimeout)
	defer cancel()
	if err := client.WriteTrajectoryAcls(aclCtx, baseURL, accessToken, trajectoryID); err != nil {
		slog.Debug("antigravity_write_trajectory_acls_failed",
			"account_id", account.ID,
			"trajectory_id", trajectoryID,
			"error", err,
		)
		return
	}

	entry.mu.Lock()
	entry.aclRegistered = true
	entry.mu.Unlock()
}

// reportAntigravityClientEventAsync 异步上报逐 RPC 客户端事件（/v1internal:recordClientEvent），
// 保持每账号稳定的 instance_uuid 与正常客户端行为基线。
func (s *AntigravityGatewayService) reportAntigravityClientEventAsync(
	ctx context.Context,
	account *Account,
	proxyURL, accessToken, rpcMethod string,
	duration time.Duration,
	rpcErr error,
) {
	if account == nil || !s.isClientEventReportingEnabled() {
		return
	}
	baseURL := resolveAntigravityForwardBaseURL(account)
	if baseURL == "" {
		return
	}
	identity := resolveAntigravityAccountIdentity(account)
	version := antigravity.GetUserAgentVersionForContext(ctx)
	projectID := strings.TrimSpace(account.GetCredential("project_id"))
	if projectID == "" {
		projectID = antigravity.ConsumerDefaultProject
	}
	status := "ok"
	meta := map[string]string{
		"instance_uuid":    identity.InstanceUUID,
		"instance_version": version,
		"rpc_method":       rpcMethod,
		"duration_ms":      strconv.FormatInt(duration.Milliseconds(), 10),
	}
	if rpcErr != nil {
		status = "error"
		meta["error_details"] = truncateString(rpcErr.Error(), 256)
	}
	meta["status"] = status
	event := &antigravity.RecordClientEventRequest{
		Project: projectID,
		IDEType: "ANTIGRAVITY",
		Metric: &antigravity.CodeAssistMetric{
			Timestamp:      time.Now().UTC().Format(time.RFC3339),
			MetricMetadata: meta,
		},
	}

	// 使用独立背景 context，避免客户端连接关闭导致异步上报立即取消。
	bgCtx := withAntigravityAccountContext(context.Background(), account)
	go func() {
		client, err := s.newAntigravityControlClient(proxyURL)
		if err != nil {
			return
		}
		rpcCtx, cancel := context.WithTimeout(bgCtx, antigravityControlRPCTimeout)
		defer cancel()
		if err := client.RecordClientEvent(rpcCtx, baseURL, accessToken, event); err != nil {
			slog.Debug("antigravity_record_client_event_failed", "account_id", account.ID, "error", err)
		}
	}()
}
