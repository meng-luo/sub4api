package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/MACOS-DO/sub4api/internal/config"
)

// Turn metadata is also used as an HTTP header, including when carried in WS JSON.

// codexTurnMetadataKeyOrder 复刻官方 CodexTurnMetadataPayload 的 serde 字段顺序
// （codex-rs/core/src/responses_metadata.rs:544-601，全部 skip_serializing_if=none）。
// serde 按 struct 声明顺序序列化，未知键走 #[serde(flatten)] 的 BTreeMap<String,String>
// （字典序、排在末尾）。Go map 的 json.Marshal 恒为字母序，与官方线序不一致，
// 上游可逐字节比对——必须显式复刻。
var codexTurnMetadataKeyOrder = [...]string{
	"installation_id",
	"session_id",
	"thread_id",
	"agent_name",
	"turn_id",
	"window_id",
	"window_number",
	"context_window_id",
	"request_kind",
	"history_initialization",
	"forked_from_thread_id",
	"forked_from_ordinal_exclusive",
	"parent_thread_id",
	"parent_turn_id",
	"root_turn_id",
	"subagent_kind",
	"thread_source",
	"turn_trigger",
	"sandbox",
	"sandbox_mode",
	"auto_review_enabled",
	"node_repl_auto_review_required",
	"node_repl_disabled",
	"workspaces",
	"code_mode_tool_names",
	"tool_namespaces_info",
	"turn_started_at_unix_ms",
	"history_ingest_requested",
	"analytics_enabled",
	// model 是 Codex 0.171.0 实测 payload 的最后一个声明字段（排在 analytics_enabled 之后），
	// reasoning_effort 紧随其后（0.174+ / 0.177.4 实测）。
	"model",
	"reasoning_effort",
	"compaction",
}

// codexJSONShape 描述一类官方 JSON 对象的线序形状。serde 语义下：
//   - order 非空：该层是 struct，键按 order（声明序）输出，order 之外的未知键
//     按字典序追加（复刻 flatten 的 BTreeMap）。
//   - order 为空：该层是 BTreeMap，键按字典序输出。
//   - fields：struct 内某键指向的子对象 kind（缺省为叶子）。
//   - values：BTreeMap 的每个 value 指向的子对象 kind（缺省为叶子）。
type codexJSONShape struct {
	order  []string
	fields map[string]string
	values string
}

// codexJSONShapes 复刻官方 turn metadata 里出现的各类对象形状。
// 依据 codex-rs core/src/responses_metadata.rs（payload 544-601、workspace 186-194、
// tool namespace 196-222）与 analytics/src/facts.rs（compaction 枚举）。
var codexJSONShapes = map[string]codexJSONShape{
	"": { // CodexTurnMetadataPayload 顶层
		order: codexTurnMetadataKeyOrder[:],
		fields: map[string]string{
			"workspaces":           "workspaces",
			"tool_namespaces_info": "tool_namespaces_info",
			"compaction":           "compaction",
		},
	},
	"workspaces":           {values: "workspace"}, // BTreeMap<path, TurnMetadataWorkspace>
	"workspace":            {order: []string{"associated_remote_urls", "latest_git_commit_hash", "has_changes"}, fields: map[string]string{"associated_remote_urls": "remote_urls"}},
	"remote_urls":          {},                    // BTreeMap<name, SanitizedGitUrl(String)>
	"tool_namespaces_info": {values: "namespace"}, // BTreeMap<name, TurnToolNamespaceInfo>
	"namespace":            {order: []string{"name", "functions"}, fields: map[string]string{"functions": "functions"}},
	"functions":            {values: "function"}, // BTreeMap<name, TurnToolFunctionInfo>
	"function":             {order: []string{"name", "direct", "code_mode_name", "deferred", "source"}},
	"compaction":           {order: []string{"trigger", "reason", "implementation", "phase", "strategy"}},
}

// orderedCodexJSONKeys 先按官方顺序取已出现的键，再把未知键按字典序追加，
// 复刻 serde struct + flatten(BTreeMap) 的混合输出。
func orderedCodexJSONKeys(object map[string]any, order []string) []string {
	keys := make([]string, 0, len(object))
	seen := make(map[string]struct{}, len(order))
	for _, key := range order {
		if _, exists := object[key]; exists {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
	}
	rest := make([]string, 0, len(object)-len(seen))
	for key := range object {
		if _, ok := seen[key]; !ok {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// writeCodexJSONString 只转义 JSON 语法必需的字节；非 ASCII 留给
// escapeCodexNonASCII 统一处理（官方 AsciiJsonFormatter 也是两层语义）。
// 与官方一致：& < > 不转义。
func writeCodexJSONString(buf *bytes.Buffer, value string) {
	_ = buf.WriteByte('"')
	start := 0
	for i := range len(value) {
		switch b := value[i]; b {
		case '"', '\\':
			_, _ = buf.WriteString(value[start:i])
			_ = buf.WriteByte('\\')
			_ = buf.WriteByte(b)
			start = i + 1
		case '\n':
			_, _ = buf.WriteString(value[start:i])
			_, _ = buf.WriteString(`\n`)
			start = i + 1
		case '\r':
			_, _ = buf.WriteString(value[start:i])
			_, _ = buf.WriteString(`\r`)
			start = i + 1
		case '\t':
			_, _ = buf.WriteString(value[start:i])
			_, _ = buf.WriteString(`\t`)
			start = i + 1
		default:
			if b < 0x20 {
				_, _ = buf.WriteString(value[start:i])
				fmt.Fprintf(buf, `\u%04x`, b)
				start = i + 1
			}
		}
	}
	_, _ = buf.WriteString(value[start:])
	_ = buf.WriteByte('"')
}

// writeCodexJSONLeaf 用关闭 HTML 转义的编码器输出标量与数组。
func writeCodexJSONLeaf(buf *bytes.Buffer, value any) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	out := encoded.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	_, _ = buf.Write(out)
	return nil
}

func writeCodexJSONObject(buf *bytes.Buffer, object map[string]any, kind string) error {
	shape := codexJSONShapes[kind]
	keys := orderedCodexJSONKeys(object, shape.order)
	_ = buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			_ = buf.WriteByte(',')
		}
		writeCodexJSONString(buf, key)
		_ = buf.WriteByte(':')
		child, ok := object[key].(map[string]any)
		if !ok {
			if err := writeCodexJSONLeaf(buf, object[key]); err != nil {
				return err
			}
			continue
		}
		childKind := shape.fields[key]
		if childKind == "" {
			childKind = shape.values
		}
		if err := writeCodexJSONObject(buf, child, childKind); err != nil {
			return err
		}
	}
	_ = buf.WriteByte('}')
	return nil
}

// escapeCodexNonASCII 复刻官方 to_ascii_json_string 的非 ASCII 转义
// （codex-rs/utils/string/src/json.rs:12-38）：只把非 ASCII 码点写成小写 \uXXXX，
// ASCII（含 & < > 与 U+007F）原样保留。官方仅在字符串片段上做该转义，
// 而合法 JSON 里的高位字节只可能出现在字符串内，故字节级后处理等价。
func escapeCodexNonASCII(raw []byte) []byte {
	for i, b := range raw {
		if b < 0x7f {
			continue
		}
		out := make([]byte, 0, len(raw)+16)
		out = append(out, raw[:i]...)
		appendEscape := func(r rune) {
			const hex = "0123456789abcdef"
			out = append(out, '\\', 'u', hex[r>>12&15], hex[r>>8&15], hex[r>>4&15], hex[r&15])
		}
		for _, r := range string(raw[i:]) {
			switch {
			case r < 0x7f:
				out = append(out, byte(r))
			case r <= 0xffff:
				appendEscape(r)
			default:
				high, low := utf16.EncodeRune(r)
				appendEscape(high)
				appendEscape(low)
			}
		}
		return out
	}
	return raw
}

func marshalCodexTurnMetadata(metadata map[string]any) ([]byte, error) {
	if metadata == nil {
		return []byte("{}"), nil
	}
	var buf bytes.Buffer
	if err := writeCodexJSONObject(&buf, metadata, ""); err != nil {
		return nil, err
	}
	return escapeCodexNonASCII(buf.Bytes()), nil
}

// Keep business metadata integers lossless when rewriting only identity fields.
func decodeCodexMetadataObject(raw string, target *map[string]any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("multiple JSON values in Codex metadata")
	}
	return nil
}

func decodeCodexTurnMetadata(raw string) (map[string]any, error) {
	var metadata map[string]any
	err := decodeCodexMetadataObject(raw, &metadata)
	return metadata, err
}

func splitCodexWindowID(value string) (string, string, bool) {
	thread, ordinal, found := strings.Cut(value, ":")
	if !found || thread == "" || ordinal == "" {
		return "", "", false
	}
	for _, digit := range ordinal {
		if digit < '0' || digit > '9' {
			return "", "", false
		}
	}
	return thread, ordinal, true
}

// normalizeCodexRequestMetadata runs after account/fingerprint projection. It
// never scopes an already-scoped ID. Core's embedded metadata is canonical;
// flat client_metadata and transport headers are compatibility projections.
// isCompact additionally identifies the legacy /responses/compact endpoint.
func normalizeCodexRequestMetadata(body []byte, headers http.Header, account *Account, isCompact bool) ([]byte, bool, error) {
	return normalizeCodexRequestMetadataWithTurnTriggerFallback(body, headers, account, isCompact, "")
}

// turnTriggerFallback supplies the default for ordinary follow-up WebSocket turns.
func normalizeCodexRequestMetadataWithTurnTriggerFallback(body []byte, headers http.Header, account *Account, isCompact bool, turnTriggerFallback string) ([]byte, bool, error) {
	if account == nil || !account.IsOpenAIOAuthLike() || !parseRawJSONView(body).IsObject() {
		return body, false, nil
	}
	if isCompact {
		// Legacy CompactionInput has no client_metadata field.
		_, err := normalizeCodexClientMetadata(map[string]any{}, headers, true)
		return body, false, err
	}
	cm := map[string]any{}
	if raw := gjson.GetBytes(body, "client_metadata"); raw.IsObject() {
		if err := decodeCodexMetadataObject(raw.Raw, &cm); err != nil {
			return body, false, err
		}
	} else if raw.Exists() {
		return body, false, nil
	}
	defaultsChanged, err := ensureCodexClientMetadataDefaults(cm, headers, body, account, false)
	if err != nil {
		return body, false, err
	}
	// 形状字段（agent_name / root_turn_id / sandbox 等）必须在 defaults 之后、
	// normalize 之前补齐：defaults 产出 ID 类字段，normalize 负责扁平投影与序列化。
	// isCompact 与 normalize 取同一判据，保证 request_kind 与 turn_trigger 联动一致。
	compactionTrigger := HasCompactionTriggerInInput(body)
	shapeChanged, err := ensureCodexMetadataShapeDefaults(
		decodeCodexClientMetadataTurnMetadata(cm, headers), cm, body, account, compactionTrigger, turnTriggerFallback)
	if err != nil {
		return body, false, err
	}
	changed, err := normalizeCodexClientMetadata(cm, headers, compactionTrigger)
	if err != nil {
		return body, false, err
	}
	changed = changed || defaultsChanged || shapeChanged
	if !changed {
		return body, false, nil
	}
	raw, err := json.Marshal(cm)
	if err != nil {
		return body, false, err
	}
	next := body
	next, err = sjson.SetRawBytes(next, "client_metadata", raw)
	if err != nil {
		return body, false, err
	}
	return next, true, nil
}

func normalizeCodexClientMetadata(cm map[string]any, headers http.Header, isCompact bool) (bool, error) {
	metadata := decodeCodexClientMetadataTurnMetadata(cm, headers)
	changed := false
	set := func(values map[string]any, key string, value any) {
		if current, exists := values[key]; exists && current == value {
			return
		}
		values[key] = value
		changed = true
	}
	for _, field := range []struct {
		metadata string
		flat     string
		header   string
	}{
		{"installation_id", "x-codex-installation-id", "x-codex-installation-id"},
		{"session_id", "session_id", "session-id"},
		{"thread_id", "thread_id", "thread-id"},
		{"turn_id", "turn_id", "turn-id"},
		{"window_id", "x-codex-window-id", "x-codex-window-id"},
		// root_turn_id 只存在于 turn metadata 与 client_metadata，官方没有对应的 HTTP 头，
		// header 名为空表示只做扁平投影（下方 headers.Set 对空名会跳过）。
		{"root_turn_id", "root_turn_id", ""},
	} {
		value, _ := metadata[field.metadata].(string)
		if value == "" {
			value, _ = cm[field.flat].(string)
		}
		if value == "" {
			value, _ = cm[field.metadata].(string)
		}
		if value == "" {
			value = headers.Get(field.header)
		}
		if value == "" {
			continue
		}
		set(cm, field.flat, value)
		if _, exists := cm[field.metadata]; exists {
			set(cm, field.metadata, value)
		}
		if len(metadata) != 0 {
			set(metadata, field.metadata, value)
		}
		if headers != nil && (field.metadata == "session_id" || field.metadata == "thread_id" || headers.Get(field.header) != "") {
			headers.Set(field.header, value)
		}
	}
	if headers != nil {
		if session, _ := cm["session_id"].(string); session != "" && headers.Get("session_id") != "" {
			headers.Set("session_id", session)
		}
		if thread, _ := cm["thread_id"].(string); thread != "" && headers.Get("x-client-request-id") != "" {
			headers.Set("x-client-request-id", thread)
		}
	}
	if isCompact {
		set(metadata, "request_kind", "compaction")
		if _, exists := cm["request_kind"]; exists {
			set(cm, "request_kind", "compaction")
		}
	}
	if len(metadata) != 0 {
		raw, err := marshalCodexTurnMetadata(metadata)
		if err != nil {
			return false, err
		}
		set(cm, openAIWSTurnMetadataHeader, string(raw))
		if headers != nil {
			headerRaw, err := sjson.DeleteBytes(raw, "tool_namespaces_info")
			if err != nil {
				return false, err
			}
			headers.Set(openAIWSTurnMetadataHeader, string(headerRaw))
		}
	}
	return changed, nil
}

func ensureCodexClientMetadataDefaults(cm map[string]any, headers http.Header, body []byte, account *Account, isCompact bool) (bool, error) {
	if cm == nil || account == nil {
		return false, nil
	}
	metadata := decodeCodexClientMetadataTurnMetadata(cm, headers)
	changed := false
	set := func(values map[string]any, key, value string) string {
		if strings.TrimSpace(value) == "" {
			return ""
		}
		if current, ok := values[key].(string); ok && strings.TrimSpace(current) != "" {
			return strings.TrimSpace(current)
		}
		values[key] = value
		changed = true
		return value
	}
	from := func(values ...any) string {
		return firstNonEmptyString(values...)
	}
	installationID := from(metadata["installation_id"], cm["x-codex-installation-id"], cm["installation_id"])
	if installationID == "" && headers != nil {
		installationID = strings.TrimSpace(headers.Get("x-codex-installation-id"))
	}
	if installationID == "" {
		installationID = strings.TrimSpace(account.GetOpenAIDeviceID())
	}
	if installationID == "" {
		installationID = deriveStableUUIDv4(fmt.Sprintf("sub2api:codex-installation:v1:%d", account.ID))
	}
	sessionID := from(metadata["session_id"], cm["session_id"])
	if sessionID == "" && headers != nil {
		sessionID = from(headers.Get("session-id"), headers.Get("session_id"), headers.Get("conversation_id"))
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(gjson.GetBytes(body, "prompt_cache_key").String())
	}
	if sessionID == "" {
		sessionID = deriveCodexFallbackSessionID(account, body)
	}
	threadID := from(metadata["thread_id"], cm["thread_id"])
	if threadID == "" && headers != nil {
		threadID = from(headers.Get("thread-id"), headers.Get("thread_id"), headers.Get("x-client-request-id"))
	}
	if threadID == "" {
		threadID = sessionID
	}
	bodyDigest := sha256.Sum256(body)
	turnID := from(metadata["turn_id"], cm["turn_id"])
	if turnID == "" && headers != nil {
		turnID = strings.TrimSpace(headers.Get("turn-id"))
	}
	if turnID == "" {
		// 官方 turn_id 是每回合新生成的 Uuid::now_v7()（core/src/turn_metadata.rs:134），
		// 时间戳位取当前时刻，与 v7 语义自洽。
		turnID = deriveStableCodexUUIDv7("sub2api:codex-turn:v1:"+sessionID+":"+hex.EncodeToString(bodyDigest[:]), time.Now().UnixMilli())
	}
	windowID := from(metadata["window_id"], cm["x-codex-window-id"], cm["window_id"])
	if windowID == "" && headers != nil {
		windowID = strings.TrimSpace(headers.Get("x-codex-window-id"))
	}
	if windowID == "" {
		windowID = threadID + ":0"
	}
	// window_number / context_window_id 是官方 turn metadata 的两个独立字段：
	// window_number 是当前自动压缩窗口序号（u64，新会话从 0 起，
	// core/src/state/auto_compact_window.rs:49-66），context_window_id 是独立的
	// Uuid::now_v7()（core/src/session/mod.rs:4484）。代理只转发不压缩，窗口序号
	// 恒为 0；context_window_id 从 thread 派生 v7，保持"每窗口一个 UUID"的形状。
	windowNumber := int64(0)
	if raw, ok := metadata["window_number"]; ok {
		switch value := raw.(type) {
		case json.Number:
			if parsed, err := value.Int64(); err == nil && parsed >= 0 {
				windowNumber = parsed
			}
		case float64:
			if value >= 0 {
				windowNumber = int64(value)
			}
		}
	}
	contextWindowID := from(metadata["context_window_id"])
	if contextWindowID == "" {
		contextWindowID = deriveStableCodexUUIDv7("sub2api:codex-context-window:v1:"+threadID+":"+strconv.FormatInt(windowNumber, 10), deriveCodexStableTimestampMs(threadID))
	}
	requestKind := from(metadata["request_kind"])
	if isCompact {
		requestKind = "compaction"
	} else if requestKind == "" {
		requestKind = "turn"
	}

	set(cm, "x-codex-installation-id", installationID)
	set(cm, "session_id", sessionID)
	set(cm, "thread_id", threadID)
	set(cm, "turn_id", turnID)
	set(cm, "x-codex-window-id", windowID)
	set(metadata, "installation_id", installationID)
	set(metadata, "session_id", sessionID)
	set(metadata, "thread_id", threadID)
	set(metadata, "turn_id", turnID)
	set(metadata, "window_id", windowID)
	set(metadata, "request_kind", requestKind)
	if _, exists := metadata["window_number"]; !exists {
		metadata["window_number"] = windowNumber
		changed = true
	}
	if _, exists := metadata["context_window_id"]; !exists {
		metadata["context_window_id"] = contextWindowID
		changed = true
	}
	if _, exists := metadata["turn_started_at_unix_ms"]; !exists {
		metadata["turn_started_at_unix_ms"] = time.Now().UnixMilli()
		changed = true
	}
	raw, err := marshalCodexTurnMetadata(metadata)
	if err != nil {
		return false, err
	}
	if current, ok := cm[openAIWSTurnMetadataHeader].(string); !ok || current != string(raw) {
		cm[openAIWSTurnMetadataHeader] = string(raw)
		changed = true
	}
	if headers != nil {
		headers.Set("x-codex-installation-id", installationID)
		headers.Set("session-id", sessionID)
		headers.Set("thread-id", threadID)
		headers.Set("x-client-request-id", threadID)
		headers.Set("x-codex-window-id", windowID)
		headers.Set("session_id", sessionID)
		headerRaw, err := sjson.DeleteBytes(raw, "tool_namespaces_info")
		if err != nil {
			return false, err
		}
		headers.Set(openAIWSTurnMetadataHeader, string(headerRaw))
	}
	return changed, nil
}

// turn metadata 的 sandbox / sandbox_mode 来自 gateway.codex_identity.*。
// 合成逻辑跑在 HTTP 与 WS 共用的纯函数里，拿不到配置，故与身份开关一样由持有配置的
// 服务在构造时发布进程级快照（默认 auto / read-only）。
var (
	codexMetadataShapeMu     sync.RWMutex
	codexMetadataSandbox     = config.CodexSandboxAuto
	codexMetadataSandboxMode = config.CodexSandboxModeReadOnly
)

// SetCodexMetadataSandbox 发布 turn metadata 的沙箱字段快照。
// sandbox 允许 auto：此时按每个请求的 User-Agent 操作系统段决定（macOS → seatbelt，
// 其余 → none），避免出现「UA 声明 Windows 却上报 seatbelt」这种自相矛盾的组合。
func SetCodexMetadataSandbox(sandbox, sandboxMode string) {
	identity := config.GatewayCodexIdentityConfig{Sandbox: sandbox, SandboxMode: sandboxMode}
	codexMetadataShapeMu.Lock()
	defer codexMetadataShapeMu.Unlock()
	codexMetadataSandbox = identity.EffectiveSandbox()
	codexMetadataSandboxMode = identity.EffectiveSandboxMode()
}

func codexMetadataSandboxSnapshot() (string, string) {
	codexMetadataShapeMu.RLock()
	defer codexMetadataShapeMu.RUnlock()
	return codexMetadataSandbox, codexMetadataSandboxMode
}

// resolveCodexSandbox 把 auto 解析成具体取值：只有 macOS 才有 seatbelt 沙箱机制，
// 其余平台一律 none。显式配置的 seatbelt / none 不参与解析。
func resolveCodexSandbox(configured, userAgent string) string {
	if configured != config.CodexSandboxAuto {
		return configured
	}
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	switch {
	case strings.Contains(ua, "mac os"), strings.Contains(ua, "macos"), strings.Contains(ua, "darwin"):
		return config.CodexSandboxSeatbelt
	default:
		return config.CodexSandboxNone
	}
}

// codexOutboundUserAgent 返回本次请求实际出站的 User-Agent：账号级自定义 UA 优先，
// 否则用网关规范 UA（与 enforceCodexIdentityHeadersWithUA 的取值链一致）。
func codexOutboundUserAgent(account *Account) string {
	if account != nil {
		if ua := strings.TrimSpace(account.GetOpenAIUserAgent()); ua != "" {
			return ua
		}
	}
	return strings.TrimSpace(codexCanonicalUserAgent())
}

// decodeCodexClientMetadataTurnMetadata 从 client_metadata 与传输头还原 turn metadata：
// body 里的内嵌对象是权威来源，缺失的键才用 transport header 补齐。
func decodeCodexClientMetadataTurnMetadata(cm map[string]any, headers http.Header) map[string]any {
	metadata := map[string]any{}
	if raw, ok := cm[openAIWSTurnMetadataHeader].(string); ok && strings.TrimSpace(raw) != "" {
		if decoded, err := decodeCodexTurnMetadata(raw); err == nil && decoded != nil {
			metadata = decoded
		}
	}
	if headers != nil {
		if raw := headers.Get(openAIWSTurnMetadataHeader); strings.TrimSpace(raw) != "" {
			if decoded, err := decodeCodexTurnMetadata(raw); err == nil {
				// A blank body trigger must not hide the transport header's declaration.
				if trigger, ok := metadata["turn_trigger"].(string); ok && strings.TrimSpace(trigger) == "" {
					delete(metadata, "turn_trigger")
				}
				for key, value := range decoded {
					if _, exists := metadata[key]; !exists {
						metadata[key] = value
					}
				}
			}
		}
	}
	return metadata
}

// ensureCodexMetadataShapeDefaults 补齐官方 CodexTurnMetadataPayload 的形状字段。
// 依据 Codex CLI 0.171.0 实测（21 键），必须在 ensureCodexClientMetadataDefaults
// 之后、normalizeCodexClientMetadata 之前调用：前者产出 ID 类字段（turn_id 等），
// 后者负责 client_metadata 扁平投影与最终序列化。补齐结果直接回写
// cm[x-codex-turn-metadata]，后续 normalize 解码后即可看到这些键。
//
// 保留客户端上报的形状字段，空白的 turn_trigger 视为未声明。
func ensureCodexMetadataShapeDefaults(metadata map[string]any, cm map[string]any, body []byte, account *Account, isCompact bool, turnTriggerFallback string) (bool, error) {
	if metadata == nil {
		return false, nil
	}
	changed := false
	setDefault := func(key string, value any) {
		if _, exists := metadata[key]; exists {
			return
		}
		metadata[key] = value
		changed = true
	}
	// parent_turn_id 存在即视为续接回合（--resume / 派生子代理的形态）。
	_, hasParentTurn := metadata["parent_turn_id"]
	setDefault("agent_name", "/root")
	if hasParentTurn {
		setDefault("history_initialization", "resume")
	} else {
		setDefault("history_initialization", "new")
	}
	turnID := firstNonEmptyString(metadata["turn_id"], cm["turn_id"])
	rootTurnID := turnID
	if parentTurnID := firstNonEmptyString(metadata["parent_turn_id"]); parentTurnID != "" {
		// 代理看不到父回合的 root，父回合即其自身时 root_turn_id == parent_turn_id。
		rootTurnID = parentTurnID
	}
	if rootTurnID != "" {
		setDefault("root_turn_id", rootTurnID)
	}
	setDefault("thread_source", "user")
	// 压缩回合的判定不能只看 isCompact：真实客户端的原生压缩请求既不带
	// compaction_trigger item、也不走 legacy 端点，只在 metadata 里带 compaction 对象
	// （request_kind=compaction、无 model）。若只认 isCompact，这类请求会被误判成普通
	// 回合，从而被补上 model 与 turn_trigger=exec，与客户端自报的形状自相矛盾。
	compactionTurn := isCompact
	if _, hasCompaction := metadata["compaction"]; hasCompaction {
		compactionTurn = true
	}
	if kind, _ := metadata["request_kind"].(string); kind == "compaction" {
		compactionTurn = true
	}
	sandbox, sandboxMode := codexMetadataSandboxSnapshot()
	userAgent := codexOutboundUserAgent(account)
	// turn_trigger 与 request_kind / 出站身份联动：压缩回合是 compaction；
	// 非压缩常规回合优先沿用显式 fallback，否则与出站 UA 身份保持一致
	// （codex_exec → exec，交互式 codex_cli_rs → user，避免出现
	// originator: codex_cli_rs 搭配 turn_trigger: exec 的自相矛盾身份）。
	if trigger, ok := metadata["turn_trigger"].(string); ok && strings.TrimSpace(trigger) == "" {
		delete(metadata, "turn_trigger")
	}
	if compactionTurn {
		setDefault("turn_trigger", "compaction")
	} else if turnTriggerFallback != "" && turnTriggerFallback != "compaction" {
		setDefault("turn_trigger", turnTriggerFallback)
	} else if strings.HasPrefix(strings.ToLower(userAgent), codexExecOriginator+"/") {
		setDefault("turn_trigger", "exec")
	} else {
		setDefault("turn_trigger", "user")
	}
	sandbox = resolveCodexSandbox(sandbox, userAgent)
	if _, exists := metadata["sandbox"]; !exists {
		metadata["sandbox"] = sandbox
		changed = true
	}
	setDefault("sandbox_mode", sandboxMode)
	setDefault("auto_review_enabled", false)
	setDefault("node_repl_auto_review_required", false)
	// 实测值：node_repl_disabled=false（旧文档写的 true 与官方实现相反）。
	setDefault("node_repl_disabled", false)
	setDefault("analytics_enabled", true)
	// 实测：正常回合末尾是 model；compaction 回合用 compaction 对象替换 model，
	// 即使 body 里仍有 model（0.171.0 抓包 001/003 对照）。代理不合成 compaction
	// 对象（其枚举未穷尽），但至少不能给压缩回合多写 model。
	if !compactionTurn {
		if model := codexMetadataModel(body); model != "" {
			setDefault("model", model)
		}
	}
	if !changed {
		return false, nil
	}
	raw, err := marshalCodexTurnMetadata(metadata)
	if err != nil {
		return false, err
	}
	cm[openAIWSTurnMetadataHeader] = string(raw)
	return true, nil
}

// codexMetadataModel 取请求体里的实际模型，不用下游别名（别名是代理侧概念，
// 官方 metadata 里的 model 是上游模型名）；body 未声明模型时不写该键。
func codexMetadataModel(body []byte) string {
	return strings.TrimSpace(lastRootJSONField(body, "model").String())
}

// deriveCodexFallbackSessionID 为完全未携带会话信号（无 header、无
// prompt_cache_key、无 metadata）的客户端合成 session_id。旧实现只按
// account.ID 派生，同一账号下所有互不相干的对话塌缩成同一个 session_id，
// 上游一眼看出「一个会话跑遍所有话题」。
// 关联键 = 账号 + 会话判别信号，优先级与内容审计的分组规则一致
// （repository/user_request_audit_conversations.go:50-58：先 join
// ResponseID/PreviousResponseID 的 'r' 链，再 join 's' 会话哈希）：
// 先真实响应链的 previous_response_id，再退到带用户锚点的 system+首条
// user 内容哈希，两者皆无才退回纯账号键。不同账号即便内容相同也不共享
// session_id——满足「会话+账号」关联。
func deriveCodexFallbackSessionID(account *Account, body []byte) string {
	// 先真实响应链：只认上游签发的 resp_* 形态（ClassifyOpenAIPreviousResponseIDKind），
	// 客户端自造的 id 不得成为关联键。
	var discriminator string
	if respID := strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").String()); respID != "" &&
		ClassifyOpenAIPreviousResponseIDKind(respID) == OpenAIPreviousResponseIDKindResponseID {
		discriminator = "resp:" + respID
	} else if anchor := deriveOpenAIAnchoredContentSessionSeed(body); anchor != "" {
		// anchored 变体必需：无用户锚点时它返回空。deriveOpenAIContentSessionSeed
		// 会把 model+tools 当成会话身份，同模型同工具的所有对话又会塌缩回同一个
		// session_id——正是本函数要修的重复问题。
		discriminator = anchor
	}
	seed := fmt.Sprintf("sub2api:codex-session:v2:%d:%s", account.ID, discriminator)
	return deriveStableCodexUUIDv7(seed, deriveCodexStableTimestampMs(seed))
}

func normalizeCodexRequestMetadataMap(payload map[string]any, headers http.Header, account *Account) error {
	if account == nil || !account.IsOpenAIOAuthLike() || payload == nil {
		return nil
	}
	cm, ok := payload["client_metadata"].(map[string]any)
	if !ok {
		if existing, exists := payload["client_metadata"]; exists && existing != nil {
			return nil
		}
		cm = map[string]any{}
	}
	isCompact := false
	if input, ok := payload["input"].([]any); ok {
		for _, raw := range input {
			if item, ok := raw.(map[string]any); ok && item["type"] == "compaction_trigger" {
				isCompact = true
				break
			}
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	defaultsChanged, err := ensureCodexClientMetadataDefaults(cm, headers, body, account, isCompact)
	if err != nil {
		return err
	}
	shapeChanged, err := ensureCodexMetadataShapeDefaults(
		decodeCodexClientMetadataTurnMetadata(cm, headers), cm, body, account, isCompact, "")
	if err != nil {
		return err
	}
	changed, err := normalizeCodexClientMetadata(cm, headers, isCompact)
	if err != nil {
		return err
	}
	if defaultsChanged || shapeChanged || changed {
		payload["client_metadata"] = cm
	}
	return nil
}

// applyCodexRequestMetadata keeps the HTTP request and the caller's body snapshot
// identical before transport compression.
func applyCodexRequestMetadata(req *http.Request, body []byte, account *Account, isCompact bool) ([]byte, error) {
	if req == nil {
		return body, nil
	}
	next, changed, err := normalizeCodexRequestMetadata(body, req.Header, account, isCompact)
	if err != nil {
		return body, err
	}
	if !changed {
		return body, nil
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	req.Body = io.NopCloser(bytes.NewReader(next))
	req.ContentLength = int64(len(next))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(next)), nil
	}
	return next, nil
}
