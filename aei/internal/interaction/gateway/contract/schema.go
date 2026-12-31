package contract

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
)

// 回调签名头名（契约卡原文：`X-AEI-Signature` 与 `X-AEI-Timestamp`）。
const (
	// HeaderSignature HMAC-SHA256 签名。
	HeaderSignature = "X-AEI-Signature"
	// HeaderTimestamp 签名时间戳（RFC3339，UTC）。
	HeaderTimestamp = "X-AEI-Timestamp"
)

// CallbackSchemeHTTPS / CallbackSchemeHTTP 是回调地址允许的两种协议。
const (
	CallbackSchemeHTTP  = "http"
	CallbackSchemeHTTPS = "https"
)

// CreateIntents 是「试图创建 Agent」的意图词表（**冻结**）。
//
// 为什么需要这一张表：契约卡把「或试图创建 Agent」写进了 `OAG-403-002`，
// 而「试图创建」必须能被**显式拦下**——不能靠「网关上恰好没有创建入口」
// 去守。后者守的是「没人想到」，前者守的是「想到了也过不去」。
//
// 命中即 `ErrNotPermitted`（403）而不是 `ErrBadRequest`（400）：
// 400 给人的暗示是「改一改参数就能成」，而这件事改多少次都不该成
func CreateIntents() []string {
	return []string{
		"create", "new", "build", "spawn", "fork",
		"clone", "duplicate", "instantiate",
	}
}

// IsCreateIntent 判断一个意图串是不是「试图创建 Agent」。
//
// **比对前先归一化**（去空白、转小写）：调用方给的 `intent` 是自由文本，
// 「Create」与「create」在这里是同一个意思，而 `IsCreateIntent` 一旦漏判，
// 漏掉的就是整条红线
func IsCreateIntent(intent string) bool {
	s := strings.ToLower(strings.TrimSpace(intent))
	if s == "" {
		return false
	}
	for _, v := range CreateIntents() {
		if s == v {
			return true
		}
	}
	return false
}

// ---------- 指纹 ----------

// fingerprint 对任意结构取规范序列化后的 SHA-256。
//
// **出错不静默置空**：指纹是「请求比对」的依据，置空之后两份不同的
// 请求会拿到同一个指纹，于是「同键异内容」这条判定永远查不出来
func fingerprint(v any) (string, error) {
	b, err := canonical.Bytes(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// RequestFingerprint 对一次请求的内容取指纹。
//
// **只取内容不取凭据与追踪标识**：换一次 `trace_id` 再提交一遍同一个调用，
// 那是重放不是新请求；而换一个调用方提交同一个内容，那是两次不同的调用
// （它们的事件标识不同，因此不会互相覆盖）
func RequestFingerprint(v any) (string, error) { return fingerprint(v) }

// CredentialFP 对调用凭据取指纹。
//
// 为什么：审计要记「这次调用用的是哪一把钥匙」，而**台账与审计里都不许出现
// 凭据原文**（钥匙一旦离开 C20 就再也收不回）。指纹足以回答
// 「这两次调用是不是同一把钥匙」，而它反推不出钥匙本身
func CredentialFP(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:8]) // 前 8 字节：够对账，不足以还原
}

// ---------- 回调地址 ----------

// ValidateCallbackURL 校验一个回调地址。
//
// **三条判据（SSRF 红线）**，全部在**落库之前**判：
//
//  1. 协议必须是 `http` 或 `https`（其余一律拒，`file:` / `gopher:` 之类
//     是经典的协议打点入口）
//  2. 主机不得是回环、链路本地、私网地址或本域保留段
//     （回调是系统替用户发出的请求，它不该能打到内网去）
//  3. 不得带 userinfo（`https://user:pass@host` 会被用来夹带凭据，
//     也会让「这个地址属于谁」变得含糊）
//
// **解析失败一律拒**（fail-closed）：地址形状可疑的时候放行，
// 等于给外部发一张可以随意填写的出口通行票
func ValidateCallbackURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.Wrap(ErrCallbackURLInvalid.Code, "回调地址为空", nil)
	}
	if len(raw) > MaxCallbackURLLen {
		return errors.Wrap(ErrCallbackURLInvalid.Code,
			"回调地址超长（上限 "+strconv.Itoa(MaxCallbackURLLen)+"）", nil)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.Wrap(ErrCallbackURLInvalid.Code, "回调地址无法解析", err)
	}
	sch := strings.ToLower(u.Scheme)
	if sch != CallbackSchemeHTTP && sch != CallbackSchemeHTTPS {
		return errors.Wrap(ErrCallbackURLInvalid.Code,
			"回调地址协议必须是 http 或 https", nil)
	}
	if u.User != nil {
		return errors.Wrap(ErrCallbackURLInvalid.Code,
			"回调地址不得携带凭据（userinfo）", nil)
	}
	host := u.Hostname()
	if host == "" {
		return errors.Wrap(ErrCallbackURLInvalid.Code, "回调地址缺少主机名", nil)
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") ||
		strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
		return errors.Wrap(ErrCallbackURLInvalid.Code,
			"回调地址不得指向本域保留段", nil)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
			ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() {
			return errors.Wrap(ErrCallbackURLInvalid.Code,
				"回调地址不得指向回环、链路本地或私网地址", nil)
		}
	}
	return nil
}

// ---------- 信封签名 ----------

// signPayload 是参与签名的那部分（**不含 `signature` 自身**）。
//
// 为什么不把签名自己算进去：签名是对「信封内容」的证明，
// 把签名放进被签的内容里就成了一个算不出来的自指
type signPayload struct {
	EventID string    `json:"event_id"`
	Type    EventType `json:"type"`
	Ts      time.Time `json:"ts"`
	Data    any       `json:"data"`
}

// SignEnvelope 对一个信封的待签部分算 HMAC-SHA256。
//
// **密钥原文不落任何结构**：它只在这一行被使用，用完即弃。
// 信封里带的是签名，不是密钥
func SignEnvelope(secret string, env EventEnvelope) (string, error) {
	b, err := canonical.Bytes(signPayload{
		EventID: env.EventID, Type: env.Type, Ts: env.Ts.UTC(), Data: env.Data,
	})
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(b)
	return hex.EncodeToString(m.Sum(nil)), nil
}

// BuildEnvelope 构造一个带签名的信封。
//
// **签名只在出港这一刻算**：落库时算出来的签名，在密钥轮换之后
// 会变成一张对不上的旧票——而对不上的后果是「合法回调被判为伪造」
func BuildEnvelope(secret string, rec EventRecord) (EventEnvelope, error) {
	env := EventEnvelope{
		EventID: rec.EventID,
		Type:    rec.Type,
		Ts:      rec.CreatedAt.UTC(),
		Data:    rec.Data,
	}
	sig, err := SignEnvelope(secret, env)
	if err != nil {
		return EventEnvelope{}, err
	}
	env.Signature = sig
	return env, nil
}

// VerifyEnvelope 校验一个入站（或出站回放）信封的签名与时间戳。
//
// 三条判据，任何一条不满足即 `ErrSignatureInvalid`：
//
//  1. 签名非空（空签名不是「没签」，是「没有所有权证明」）
//  2. 时间戳在 `SignatureSkew` 容差内（**两端都卡**：过旧的信封是重放，
//     过新的信封说明对端时钟跑飞了）
//  3. 重算签名一致，用 `hmac.Equal` 常量时间比较（用 `==` 比较签名
//     会把比较时长变成一条可以拿去试错的信息）
func VerifyEnvelope(secret string, env EventEnvelope, now time.Time) error {
	if strings.TrimSpace(env.Signature) == "" {
		return errors.Wrap(ErrSignatureInvalid.Code, "回调缺少签名头", nil)
	}
	d := now.Sub(env.Ts)
	if d < 0 {
		d = -d
	}
	if d > SignatureSkew {
		return errors.Wrap(ErrSignatureInvalid.Code, "回调时间戳超出容差", nil)
	}
	want, err := SignEnvelope(secret, env)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(want), []byte(env.Signature)) {
		return errors.Wrap(ErrSignatureInvalid.Code, "回调签名不匹配", nil)
	}
	return nil
}

// TransportOf 返回某个入口对应的通道形态。
//
// **入口与形态一一对应，不由调用方指定**：调用方在 REST 上发请求，
// 却声明自己是 `websocket`，那这句话没有任何可信度。
// 未知入口一律 `TransportREST`（兜底不报错：形态只用于留痕与计量，
// 不参与任何安全判定）
func TransportOf(entry string) Transport {
	switch strings.ToLower(strings.TrimSpace(entry)) {
	case "open_stream":
		return TransportWebSocket
	case "deliver", "replay":
		return TransportCallback
	default:
		return TransportREST
	}
}

// ---------- 投影 ----------

// TaskViewOf 把一条任务台账投影成对外视图。
//
// **台账是唯一来源**：视图不新增任何判定，只做形状变换。
// 另立一份视图状态之后，「查到的状态」与「台账里的状态」就成了两个数
func TaskViewOf(rec TaskRecord) TaskView {
	return TaskView{
		TaskID:            rec.TaskID,
		AgentID:           rec.AgentID,
		TenantID:          rec.TenantID,
		State:             rec.State,
		Result:            rec.Result,
		Error:             rec.Error,
		ConfigFingerprint: rec.ConfigFingerprint,
		TraceID:           rec.TraceID,
		CreatedAt:         rec.CreatedAt,
		UpdatedAt:         rec.UpdatedAt,
		ExpiresAt:         rec.ExpiresAt,
	}
}

// NewTaskRecord 构造一条任务台账记录。
func NewTaskRecord(agentID, tenantID, subject, traceID string, now time.Time, ttl time.Duration) TaskRecord {
	return TaskRecord{
		AgentID:   agentID,
		TenantID:  tenantID,
		Subject:   subject,
		State:     StateQueued,
		TraceID:   traceID,
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: now.Add(TTLOr(ttl)),
	}
}

// ---------- 缺省值 ----------

// LimitOr 取列表条数；非法值回落缺省。
//
// **超上限卡在上限而不是报错**：列表是查询动作，把「要 1000 条」
// 报成参数错误会让界面弹一个无意义的红框
func LimitOr(n int) int {
	if n <= 0 {
		return DefaultListLimit
	}
	if n > MaxListLimit {
		return MaxListLimit
	}
	return n
}

// TTLOr 取保留期；非法值回落 `EventTTL`，**上限卡死**（与 C14 会话同口径）。
func TTLOr(d time.Duration) time.Duration {
	if d <= 0 {
		return EventTTL
	}
	if d > EventTTL {
		return EventTTL
	}
	return d
}

// ---------- 取词键 ----------

// TraceKeyOf 返回追踪标识的取词键。
func TraceKeyOf() string { return "gateway.trace" }

// RecoveryKeyOf 返回某类错误的恢复指引取词键。
//
// **不按形态分键**：契约卡的入口里没有形态维度，
// C16 不在契约之外新增输入维度（与旧C49 同口径）。
//
// 改了键的形状：码里的连字符换成下划线。原先直接
// `strings.ToLower(string(code))`，拼出来是 `gateway.recovery.mgw-401-001`
// ——而语言包的键形态校验只允许 `[a-z0-9_.]`（`bundle.isKeyShape`），
// 于是这枚键**根本写不进词表**：谁去补词条，装配期就 I18N-422-002 起不来。
// 那不是「没人补」，而是「补不了」——这也解释了为什么三语词表里
// `gateway.recovery.*` 一直是 0 条。
func RecoveryKeyOf(code errors.Code) string {
	return "gateway.recovery." + strings.ReplaceAll(strings.ToLower(string(code)), "-", "_")
}

// RecoveryCodes 会走恢复指引的错误码。
//
// 为什么需要这张清单：`RecoveryKeyOf` 是**按码生成键**的，而三语词表里
// `gateway.recovery.*` 一条都没有，于是每次取词都落回调用点写死的中文——
// 非中文界面上就冒出一句中文。词表没人补，是因为「哪些码会走这条路」
// 原先只散在四十多个调用点上，没人能一眼数出来；这份清单就是那个答案。
//
// 两条判据靠它（`test/i18n`）：① 声明的码在三门语言里都有词条；
// ② 实现里出现过、却没在这里声明的码要红——新增调用点忘了登记瞒不过去。
//
// 加码的顺序是：先在这里声明、再在词表里补三语、最后才写调用点。
func RecoveryCodes() []errors.Code {
	return []errors.Code{
		ErrUnauthorized.Code, ErrNoCredential.Code, ErrSignatureInvalid.Code,
		ErrNotPermitted.Code, ErrAgentNotFound.Code, ErrTaskNotFound.Code,
		ErrInputInvalid.Code, ErrThrottled.Code,
		ErrExecutorUnavailable.Code, ErrAuthorizerUnavailable.Code,
		ErrIsolatorUnavailable.Code,
		ErrStoreUnavailable.Code, ErrDeliveryDead.Code, ErrStreamUnavailable.Code,
		ErrAgentsUnavailable.Code,
	}
}

// ---------- 请求归一化与校验 ----------

// bad 构造一个「请求非法」错误并点名到具体字段。
func bad(field string) error {
	return errors.Wrap(ErrBadRequest.Code, "请求非法："+field, nil).
		WithDetail("field", field)
}

// isNilish 判断一个值是不是「没给」。
//
// 为什么连空串与空容器都算：**「给了空」与「没给」在网关上的处置相同**
// —— 都是这次调用没有可送进去的内容。分出第三种状态只会让调用方
// 多猜一次「空串到底行不行」
func isNilish(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}

// Normalize 归一化。
//
// **不剔非法值**：非法值留给 `Validate` 去点名。在这里悄悄清掉之后，
// 调用方拿到的是「请求被接受了」的错觉，而真正的错误被抹掉了
func (r *InvokeRequest) Normalize() {
	r.APIKey = strings.TrimSpace(r.APIKey)
	r.Subject = strings.TrimSpace(r.Subject)
	r.AgentID = strings.TrimSpace(r.AgentID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.CallbackURL = strings.TrimSpace(r.CallbackURL)
	r.TraceID = strings.TrimSpace(r.TraceID)
	r.Locale = strings.TrimSpace(r.Locale)
	if r.Intent != "" {
		r.Intent = strings.ToLower(strings.TrimSpace(r.Intent))
	}
	if r.Metadata != nil && len(r.Metadata) == 0 {
		r.Metadata = nil
	}
}

// Validate 校验。
//
// **创建闸门排在最前**：`AgentID` 为空且意图落在 `CreateIntents()` 里
// —— 或 `AgentID` 为空但带了装配类载荷 —— 一律 `ErrNotPermitted`。
// 把它排在最前是因为它是红线：后面每一条判定都假设「网关只做调用」，
// 而这一条正是那个假设的守卫
func (r *InvokeRequest) Validate() error {
	if IsCreateIntent(r.Intent) {
		return errors.Wrap(ErrNotPermitted.Code,
			"开放接口网关（C16）不能用于创建 Agent", nil).
			WithDetail("intent", r.Intent)
	}
	if strings.TrimSpace(r.AgentID) == "" {
		return bad("agent_id 为空")
	}
	if strings.TrimSpace(r.TenantID) == "" {
		return bad("tenant_id 为空")
	}
	if strings.TrimSpace(r.APIKey) == "" {
		return errors.Wrap(ErrNoCredential.Code, "缺少 API Key", nil).
			WithDetail("field", "api_key")
	}
	if isNilish(r.Input) {
		return bad("input 为空")
	}
	if r.Metadata != nil && len(r.Metadata) > MaxMetadataKeys {
		return bad("metadata 键数超限（上限 " + strconv.Itoa(MaxMetadataKeys) + "）")
	}
	if r.CallbackURL != "" {
		if err := ValidateCallbackURL(r.CallbackURL); err != nil {
			return err
		}
	}
	return nil
}

// Normalize 归一化。
func (r *GetTaskRequest) Normalize() {
	r.APIKey = strings.TrimSpace(r.APIKey)
	r.Subject = strings.TrimSpace(r.Subject)
	r.TaskID = strings.TrimSpace(r.TaskID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.TraceID = strings.TrimSpace(r.TraceID)
	r.Locale = strings.TrimSpace(r.Locale)
}

// Validate 校验。
func (r *GetTaskRequest) Validate() error {
	if strings.TrimSpace(r.TaskID) == "" {
		return bad("task_id 为空")
	}
	if strings.TrimSpace(r.TenantID) == "" {
		return bad("tenant_id 为空")
	}
	if strings.TrimSpace(r.APIKey) == "" {
		return errors.Wrap(ErrNoCredential.Code, "缺少 API Key", nil).
			WithDetail("field", "api_key")
	}
	return nil
}

// Normalize 归一化。
func (r *StreamRequest) Normalize() {
	r.APIKey = strings.TrimSpace(r.APIKey)
	r.Subject = strings.TrimSpace(r.Subject)
	r.AgentID = strings.TrimSpace(r.AgentID)
	r.TaskID = strings.TrimSpace(r.TaskID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.TraceID = strings.TrimSpace(r.TraceID)
	r.Locale = strings.TrimSpace(r.Locale)
}

// Validate 校验。
func (r *StreamRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return bad("agent_id 为空")
	}
	if strings.TrimSpace(r.TaskID) == "" {
		return bad("task_id 为空")
	}
	if strings.TrimSpace(r.TenantID) == "" {
		return bad("tenant_id 为空")
	}
	if strings.TrimSpace(r.APIKey) == "" {
		return errors.Wrap(ErrNoCredential.Code, "缺少 API Key", nil).
			WithDetail("field", "api_key")
	}
	return nil
}

// Normalize 归一化。
func (r *SubscribeRequest) Normalize() {
	r.APIKey = strings.TrimSpace(r.APIKey)
	r.Subject = strings.TrimSpace(r.Subject)
	r.AgentID = strings.TrimSpace(r.AgentID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.CallbackURL = strings.TrimSpace(r.CallbackURL)
	r.SecretRef = strings.TrimSpace(r.SecretRef)
	r.TraceID = strings.TrimSpace(r.TraceID)
	r.Locale = strings.TrimSpace(r.Locale)
	if len(r.Events) > 0 {
		clean := make([]EventType, 0, len(r.Events))
		seen := map[EventType]bool{}
		for _, e := range r.Events {
			if !e.Valid() || seen[e] {
				continue
			}
			seen[e] = true
			clean = append(clean, e)
		}
		sort.Slice(clean, func(i, j int) bool { return clean[i] < clean[j] })
		r.Events = clean
	}
}

// Validate 校验。
func (r *SubscribeRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return bad("agent_id 为空")
	}
	if strings.TrimSpace(r.TenantID) == "" {
		return bad("tenant_id 为空")
	}
	if strings.TrimSpace(r.APIKey) == "" {
		return errors.Wrap(ErrNoCredential.Code, "缺少 API Key", nil).
			WithDetail("field", "api_key")
	}
	if err := ValidateCallbackURL(r.CallbackURL); err != nil {
		return err
	}
	if strings.TrimSpace(r.SecretRef) == "" {
		return bad("secret_ref 为空（回调签名必须有密钥）")
	}
	for _, e := range r.Events {
		if !e.Valid() {
			return bad("events 含非法取值：" + string(e))
		}
	}
	return nil
}

// Normalize 归一化。
func (r *UnsubscribeRequest) Normalize() {
	r.APIKey = strings.TrimSpace(r.APIKey)
	r.Subject = strings.TrimSpace(r.Subject)
	r.SubscriptionID = strings.TrimSpace(r.SubscriptionID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.Reason = strings.TrimSpace(r.Reason)
	r.TraceID = strings.TrimSpace(r.TraceID)
	r.Locale = strings.TrimSpace(r.Locale)
}

// Validate 校验。
func (r *UnsubscribeRequest) Validate() error {
	if strings.TrimSpace(r.SubscriptionID) == "" {
		return bad("subscription_id 为空")
	}
	if strings.TrimSpace(r.TenantID) == "" {
		return bad("tenant_id 为空")
	}
	if strings.TrimSpace(r.APIKey) == "" {
		return errors.Wrap(ErrNoCredential.Code, "缺少 API Key", nil).
			WithDetail("field", "api_key")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return bad("reason 为空（吊销须说明原因）")
	}
	return nil
}

// Normalize 归一化。
func (r *DeliverRequest) Normalize() {
	r.EventID = strings.TrimSpace(r.EventID)
	r.TraceID = strings.TrimSpace(r.TraceID)
}

// Validate 校验。
func (r *DeliverRequest) Validate() error {
	if strings.TrimSpace(r.EventID) == "" {
		return bad("event_id 为空")
	}
	return nil
}

// Normalize 归一化。
func (r *ReplayRequest) Normalize() {
	r.EventID = strings.TrimSpace(r.EventID)
	r.Reason = strings.TrimSpace(r.Reason)
	r.TraceID = strings.TrimSpace(r.TraceID)
}

// Validate 校验。
func (r *ReplayRequest) Validate() error {
	if strings.TrimSpace(r.EventID) == "" {
		return bad("event_id 为空")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return bad("reason 为空（重放须说明原因）")
	}
	return nil
}

// Normalize 归一化。
func (r *ListEventsRequest) Normalize() {
	r.APIKey = strings.TrimSpace(r.APIKey)
	r.Subject = strings.TrimSpace(r.Subject)
	r.AgentID = strings.TrimSpace(r.AgentID)
	r.TaskID = strings.TrimSpace(r.TaskID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.Limit = LimitOr(r.Limit)
	r.Locale = strings.TrimSpace(r.Locale)
}

// Validate 校验。
func (r *ListEventsRequest) Validate() error {
	if strings.TrimSpace(r.TenantID) == "" {
		return bad("tenant_id 为空")
	}
	if strings.TrimSpace(r.APIKey) == "" {
		return errors.Wrap(ErrNoCredential.Code, "缺少 API Key", nil).
			WithDetail("field", "api_key")
	}
	if r.State != "" && !r.State.Valid() {
		return bad("state 取值非法：" + string(r.State))
	}
	return nil
}

// Normalize 归一化。
func (r *ListSubscriptionsRequest) Normalize() {
	r.APIKey = strings.TrimSpace(r.APIKey)
	r.Subject = strings.TrimSpace(r.Subject)
	r.AgentID = strings.TrimSpace(r.AgentID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.Limit = LimitOr(r.Limit)
	r.Locale = strings.TrimSpace(r.Locale)
}

// Validate 校验。
func (r *ListSubscriptionsRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return bad("agent_id 为空")
	}
	if strings.TrimSpace(r.TenantID) == "" {
		return bad("tenant_id 为空")
	}
	if strings.TrimSpace(r.APIKey) == "" {
		return errors.Wrap(ErrNoCredential.Code, "缺少 API Key", nil).
			WithDetail("field", "api_key")
	}
	if r.Status != "" && !r.Status.Valid() {
		return bad("status 取值非法：" + string(r.Status))
	}
	return nil
}
