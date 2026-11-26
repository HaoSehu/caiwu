package sms

// sms 域写路径（批次 B + C）的领域层与 HTTP 层单测。
//
// # 四类覆盖（任务要求：成功 / 401 / 403 / 越权404 / 仓储故障500）
//
//  1. **成功**：签名/模板的 CRUD、状态机推进、通道/路由 CRUD、发放、
//     账户调整、设置读写、定价写入；
//  2. **401**：无 claims；
//  3. **403**：client 令牌打管理端 / admin 令牌打会员端；
//  4. **越权 404**：他人签名/模板（仓储返回 ErrWriteNotFound）、
//     不存在的通道/路由/账户；
//  5. **500**：仓储故障不得返回零值，也不得被误映射成 404。
//
// # 本文件额外钉死的硬规则
//
//  - **C-SMS-004**：改名称/内容必须把状态重置为 pending 并清空审核记录；
//  - **状态机闭集**：offline → submit 必须 409，approved → delete 必须 409；
//  - **无落库字段 422**：preferred_channel_id / credentials / billing_status /
//    per_signature_hourly_limit / pricing rules[] 全部 422，不静默丢弃；
//  - **删除语义**：只允许 draft / rejected 物理删除；
//  - **金额与条数**：发放的 total_count = 份数 × 每份条数，且不产生任何金额。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 替身
// ─────────────────────────────────────────────────────────────

// memSignatureWriteRepo 是签名写仓储的内存替身。
type memSignatureWriteRepo struct {
	rows   map[uint64]*SignatureWriteRecord
	nextID uint64
	// err 若非 nil，所有方法都返回它（模拟仓储故障）。
	err error
	// lastNameTaken* 记录最近一次 NameTaken 的参数（断言用）。
	gotUserID     uint64
	gotNormalized string
	gotExcludeID  uint64
	// lastApprovedProviderSignID 记录最近一次 Approve 传入的上游签名 ID。
	lastApprovedProviderSignID string
	gotUpdateExpect            SignatureStatus
}

func newMemSignatureWriteRepo(rows ...*SignatureWriteRecord) *memSignatureWriteRepo {
	m := &memSignatureWriteRepo{rows: map[uint64]*SignatureWriteRecord{}, nextID: 100}
	for _, r := range rows {
		cp := *r
		m.rows[r.ID] = &cp
		if r.ID >= m.nextID {
			m.nextID = r.ID + 1
		}
	}
	return m
}

func (m *memSignatureWriteRepo) GetForWrite(_ context.Context, id uint64) (*SignatureWriteRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	row, ok := m.rows[id]
	if !ok {
		return nil, ErrWriteNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memSignatureWriteRepo) GetOwnedForWrite(_ context.Context, userID, id uint64) (*SignatureWriteRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform {
		return nil, ErrWriteNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memSignatureWriteRepo) NameTaken(_ context.Context, userID uint64, normalizedName string, excludeID uint64) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	m.gotUserID, m.gotNormalized, m.gotExcludeID = userID, normalizedName, excludeID
	for _, row := range m.rows {
		if row.UserID == userID && row.NormalizedName == normalizedName && row.ID != excludeID {
			return true, nil
		}
	}
	return false, nil
}

func (m *memSignatureWriteRepo) Insert(_ context.Context, userID uint64, in SignatureInput, normalizedName string) (uint64, error) {
	if m.err != nil {
		return 0, m.err
	}
	id := m.nextID
	m.nextID++
	channelType, signType := signatureColumns(in.SourceType)
	m.rows[id] = &SignatureWriteRecord{
		ID: id, UserID: userID, Name: in.Name, NormalizedName: normalizedName,
		Status: SignatureDraft, ChannelType: channelType, SignType: signType,
		Remark: in.Remark, SourceProof: in.SourceProof,
	}
	return id, nil
}

func (m *memSignatureWriteRepo) UpdateContent(
	_ context.Context, userID, id uint64, expected SignatureStatus,
	in SignatureInput, normalizedName string, submittedAt time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || row.Status != expected {
		return ErrWriteConflict
	}
	m.gotUpdateExpect = expected
	channelType, signType := signatureColumns(in.SourceType)
	row.Name = in.Name
	row.NormalizedName = normalizedName
	row.ChannelType = channelType
	row.SignType = signType
	row.Remark = in.Remark
	row.SourceProof = in.SourceProof
	row.Status = SignaturePending
	row.RejectReason = ""
	row.ReviewedAt = nil
	row.ProviderSignID = ""
	row.ProviderStatus = ""
	t := submittedAt
	row.SubmittedAt = &t
	return nil
}

func (m *memSignatureWriteRepo) Submit(
	_ context.Context, userID, id uint64, expected SignatureStatus, submittedAt time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || row.Status != expected {
		return ErrWriteConflict
	}
	row.Status = SignaturePending
	t := submittedAt
	row.SubmittedAt = &t
	row.RejectReason = ""
	return nil
}

func (m *memSignatureWriteRepo) ClientOffline(
	_ context.Context, userID, id uint64, expected SignatureStatus,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || row.Status != expected {
		return ErrWriteConflict
	}
	row.Status = SignatureOffline
	return nil
}

func (m *memSignatureWriteRepo) Delete(
	_ context.Context, userID, id uint64, expected SignatureStatus,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || row.Status != expected {
		return ErrWriteConflict
	}
	delete(m.rows, id)
	return nil
}

func (m *memSignatureWriteRepo) Approve(
	_ context.Context, id uint64, expected SignatureStatus,
	providerSignID string, reviewerID uint64, at time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.Status != expected {
		return ErrWriteConflict
	}
	row.Status = SignatureApproved
	row.RejectReason = ""
	t := at
	row.ReviewedAt = &t
	row.ProviderStatus = "approved"
	// 与生产 SQL 同口径：非空才覆盖（空串保留原值）。
	m.lastApprovedProviderSignID = providerSignID
	if providerSignID != "" {
		row.ProviderSignID = providerSignID
	}
	return nil
}

func (m *memSignatureWriteRepo) Reject(
	_ context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.Status != expected {
		return ErrWriteConflict
	}
	row.Status = SignatureRejected
	row.RejectReason = reason
	t := at
	row.ReviewedAt = &t
	return nil
}

func (m *memSignatureWriteRepo) AdminOffline(
	_ context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.Status != expected {
		return ErrWriteConflict
	}
	row.Status = SignatureOffline
	row.RejectReason = reason
	t := at
	row.ReviewedAt = &t
	return nil
}

// memTemplateWriteRepo 是模板写仓储的内存替身。
type memTemplateWriteRepo struct {
	rows    map[uint64]*TemplateWriteRecord
	nextID  uint64
	err     error
	gotVars []string
}

func newMemTemplateWriteRepo(rows ...*TemplateWriteRecord) *memTemplateWriteRepo {
	m := &memTemplateWriteRepo{rows: map[uint64]*TemplateWriteRecord{}, nextID: 500}
	for _, r := range rows {
		cp := *r
		m.rows[r.ID] = &cp
		if r.ID >= m.nextID {
			m.nextID = r.ID + 1
		}
	}
	return m
}

func (m *memTemplateWriteRepo) GetTemplateForWrite(_ context.Context, id uint64) (*TemplateWriteRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	row, ok := m.rows[id]
	if !ok {
		return nil, ErrTemplateNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memTemplateWriteRepo) GetOwnedTemplateForWrite(_ context.Context, userID, id uint64) (*TemplateWriteRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform {
		return nil, ErrTemplateNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memTemplateWriteRepo) InsertTemplate(_ context.Context, userID uint64, in TemplateInput, variables []string) (uint64, error) {
	if m.err != nil {
		return 0, m.err
	}
	m.gotVars = variables
	id := m.nextID
	m.nextID++
	sigID := in.SignatureID
	m.rows[id] = &TemplateWriteRecord{
		ID: id, UserID: userID, Name: in.Name, Scene: templateSceneFromCategory[in.Category],
		Content: in.Content, Variables: variables, Remark: in.Remark,
		Status: templateStatusDraft, SignatureID: &sigID,
	}
	return id, nil
}

func (m *memTemplateWriteRepo) UpdateTemplateContent(
	_ context.Context, userID, id uint64, expected SignatureStatus,
	in TemplateInput, variables []string, submittedAt time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || SignatureStatus(row.Status) != expected {
		return ErrWriteConflict
	}
	m.gotVars = variables
	row.Name = in.Name
	row.Scene = templateSceneFromCategory[in.Category]
	row.Content = in.Content
	row.Variables = variables
	row.Remark = in.Remark
	row.Status = templateStatusPendingDB
	row.RejectReason = ""
	t := submittedAt
	_ = t
	return nil
}

func (m *memTemplateWriteRepo) SubmitTemplate(
	_ context.Context, userID, id uint64, expected SignatureStatus, submittedAt time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || SignatureStatus(row.Status) != expected {
		return ErrWriteConflict
	}
	row.Status = templateStatusPendingDB
	row.RejectReason = ""
	return nil
}

func (m *memTemplateWriteRepo) DeleteTemplate(
	_ context.Context, userID, id uint64, expected SignatureStatus,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || SignatureStatus(row.Status) != expected {
		return ErrWriteConflict
	}
	delete(m.rows, id)
	return nil
}

func (m *memTemplateWriteRepo) ApproveTemplate(
	_ context.Context, id uint64, expected SignatureStatus, reviewerID uint64, at time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || SignatureStatus(row.Status) != expected {
		return ErrWriteConflict
	}
	row.Status = templateStatusApproved
	row.RejectReason = ""
	return nil
}

// AdminOfflineTemplate 是管理端强制下线的测试替身。
func (m *memTemplateWriteRepo) AdminOfflineTemplate(
	_ context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || SignatureStatus(row.Status) != expected {
		return ErrWriteConflict
	}
	row.Status = string(SignatureOffline)
	row.RejectReason = reason
	return nil
}

func (m *memTemplateWriteRepo) RejectTemplate(
	_ context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time,
) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.rows[id]
	if !ok || SignatureStatus(row.Status) != expected {
		return ErrWriteConflict
	}
	row.Status = templateStatusRejected
	row.RejectReason = reason
	return nil
}

// memChannelWriteRepo 是通道与路由写仓储的内存替身。
type memChannelWriteRepo struct {
	channels           map[uint64]*ChannelWriteRecord
	routes             map[uint64]*ChannelRoute
	nextCh             uint64
	nextRt             uint64
	err                error
	gotInsertChannel   ChannelInput
	gotUpdateChannelID uint64
	gotRoute           RouteInput
}

func newMemChannelWriteRepo() *memChannelWriteRepo {
	return &memChannelWriteRepo{
		channels: map[uint64]*ChannelWriteRecord{}, routes: map[uint64]*ChannelRoute{},
		nextCh: 900, nextRt: 700,
	}
}

func (m *memChannelWriteRepo) GetChannelForWrite(_ context.Context, id uint64) (*ChannelWriteRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	row, ok := m.channels[id]
	if !ok {
		return nil, ErrAdminChannelNotFound
	}
	cp := *row
	return &cp, nil
}

func (m *memChannelWriteRepo) ChannelCodeTaken(_ context.Context, code string, excludeID uint64) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	for id, row := range m.channels {
		if row.Code == code && id != excludeID {
			return true, nil
		}
	}
	return false, nil
}

func (m *memChannelWriteRepo) InsertChannel(_ context.Context, in ChannelInput) (uint64, error) {
	if m.err != nil {
		return 0, m.err
	}
	m.gotInsertChannel = in
	id := m.nextCh
	m.nextCh++
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	priority := uint16(100)
	if in.Priority != nil {
		priority = uint16(*in.Priority) //nolint:gosec // 测试数据
	}
	m.channels[id] = &ChannelWriteRecord{
		ID: id, Code: in.Code, Name: in.Name, Driver: in.Driver,
		Enabled: enabled, Priority: priority, Endpoint: in.Endpoint,
	}
	return id, nil
}

func (m *memChannelWriteRepo) UpdateChannel(_ context.Context, id uint64, in ChannelInput) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.channels[id]
	if !ok {
		return ErrWriteConflict
	}
	m.gotUpdateChannelID = id
	row.Code = in.Code
	row.Name = in.Name
	row.Driver = in.Driver
	if in.Enabled != nil {
		row.Enabled = *in.Enabled
	}
	if in.Priority != nil {
		row.Priority = uint16(*in.Priority) //nolint:gosec // 测试数据
	}
	row.Endpoint = in.Endpoint
	return nil
}

func (m *memChannelWriteRepo) CountRoutesByChannel(_ context.Context, channelID uint64) (int64, error) {
	if m.err != nil {
		return 0, m.err
	}
	var n int64
	for _, rt := range m.routes {
		if rt.ChannelID == channelID {
			n++
		}
	}
	return n, nil
}

func (m *memChannelWriteRepo) DeleteChannel(_ context.Context, id uint64) error {
	if m.err != nil {
		return m.err
	}
	if _, ok := m.channels[id]; !ok {
		return ErrWriteConflict
	}
	delete(m.channels, id)
	return nil
}

func (m *memChannelWriteRepo) GetRouteForWrite(_ context.Context, id uint64) (*ChannelRoute, error) {
	if m.err != nil {
		return nil, m.err
	}
	row, ok := m.routes[id]
	if !ok {
		return nil, ErrWriteNotFound
	}
	cp := *row
	if ch, ok := m.channels[cp.ChannelID]; ok {
		cp.ChannelName = ch.Name
	}
	return &cp, nil
}

func (m *memChannelWriteRepo) InsertRoute(_ context.Context, in RouteInput) (uint64, error) {
	if m.err != nil {
		return 0, m.err
	}
	m.gotRoute = in
	id := m.nextRt
	m.nextRt++
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	rt := &ChannelRoute{
		ID: id, UserID: in.UserID, ChannelID: in.ChannelID, Priority: uint16(in.Priority), //nolint:gosec // 测试数据
		SignatureID: in.SignatureID, TemplateID: in.TemplateID, Category: in.Category,
		MatchType: "all", Enabled: enabled,
	}
	if ch, ok := m.channels[in.ChannelID]; ok {
		rt.ChannelName = ch.Name
	}
	m.routes[id] = rt
	return id, nil
}

func (m *memChannelWriteRepo) UpdateRoute(_ context.Context, id uint64, in RouteInput) error {
	if m.err != nil {
		return m.err
	}
	row, ok := m.routes[id]
	if !ok {
		return ErrWriteConflict
	}
	row.UserID = in.UserID
	row.ChannelID = in.ChannelID
	row.Priority = uint16(in.Priority) //nolint:gosec // 测试数据
	row.SignatureID = in.SignatureID
	row.TemplateID = in.TemplateID
	row.Category = in.Category
	if in.Enabled != nil {
		row.Enabled = *in.Enabled
	}
	return nil
}

func (m *memChannelWriteRepo) DeleteRoute(_ context.Context, id uint64) error {
	if m.err != nil {
		return m.err
	}
	if _, ok := m.routes[id]; !ok {
		return ErrWriteConflict
	}
	delete(m.routes, id)
	return nil
}

// memGrantRepo 是发放仓储的内存替身。
type memGrantRepo struct {
	pack     *ResourcePack
	err      error
	gotInput GrantInput
	gotUser  uint64
}

func (m *memGrantRepo) Grant(_ context.Context, userID uint64, in GrantInput, now time.Time) (*ResourcePack, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.gotInput, m.gotUser = in, userID
	if m.pack != nil {
		return m.pack, nil
	}
	return &ResourcePack{
		ID: 42, UserID: userID, PackageNo: "SP20261121120000ABCD1234",
		Name: "体验包", Source: "admin_grant",
		TotalCount: 1000, RemainingCount: 1000, Status: "active",
		EffectiveAt: now, ExpiresAt: now.AddDate(0, 0, 30),
	}, nil
}

// memAccountWriteRepo 是账户与设置写仓储的内存替身。
type memAccountWriteRepo struct {
	settings   *AccountSettingsRow
	tenant     map[string]string
	platform   map[string]string
	payg       bool
	priceCents int64
	err        error
	gotAnti    [3]any
	gotSmart   [2]any
}

func newMemAccountWriteRepo(userID uint64) *memAccountWriteRepo {
	return &memAccountWriteRepo{
		settings: &AccountSettingsRow{
			UserID: userID, AntiAbuseEnabled: true, AntiAbuseIntervalSeconds: 30,
			AntiAbusePhoneHourLimit: 5, AntiAbusePhoneDayLimit: 10,
		},
		tenant: map[string]string{}, platform: map[string]string{},
	}
}

func (m *memAccountWriteRepo) AccountExists(_ context.Context, userID uint64) (bool, error) {
	if m.err != nil {
		return false, m.err
	}
	return m.settings != nil && m.settings.UserID == userID, nil
}

func (m *memAccountWriteRepo) SetPaygEnabled(_ context.Context, userID uint64, enabled bool) error {
	if m.err != nil {
		return m.err
	}
	m.payg = enabled
	return nil
}

func (m *memAccountWriteRepo) SetTenantPriceCents(_ context.Context, userID uint64, cents int64) error {
	if m.err != nil {
		return m.err
	}
	m.priceCents = cents
	return nil
}

func (m *memAccountWriteRepo) AccountSettings(_ context.Context, userID uint64) (*AccountSettingsRow, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.settings == nil || m.settings.UserID != userID {
		return nil, ErrAdminAccountNotFound
	}
	cp := *m.settings
	return &cp, nil
}

func (m *memAccountWriteRepo) GetTenantSetting(_ context.Context, userID uint64, key string) (string, bool, error) {
	if m.err != nil {
		return "", false, m.err
	}
	v, ok := m.tenant[key]
	return v, ok, nil
}

func (m *memAccountWriteRepo) GetEffectiveSetting(_ context.Context, userID uint64, key string) (string, bool, error) {
	if m.err != nil {
		return "", false, m.err
	}
	if v, ok := m.tenant[key]; ok {
		return v, true, nil
	}
	if v, ok := m.platform[key]; ok {
		return v, true, nil
	}
	return "", false, nil
}

func (m *memAccountWriteRepo) UpsertTenantSetting(_ context.Context, userID uint64, key, valueJSON string) error {
	if m.err != nil {
		return m.err
	}
	m.tenant[key] = valueJSON
	return nil
}

func (m *memAccountWriteRepo) UpdateAntiAbuseColumns(
	_ context.Context, userID uint64, enabled bool, intervalSeconds, phoneDayLimit int64,
) error {
	if m.err != nil {
		return m.err
	}
	m.gotAnti = [3]any{enabled, intervalSeconds, phoneDayLimit}
	m.settings.AntiAbuseEnabled = enabled
	m.settings.AntiAbuseIntervalSeconds = intervalSeconds
	m.settings.AntiAbusePhoneDayLimit = phoneDayLimit
	return nil
}

func (m *memAccountWriteRepo) UpdateSmartCheckColumns(
	_ context.Context, userID uint64, enabled bool, overridesJSON string,
) error {
	if m.err != nil {
		return m.err
	}
	m.gotSmart = [2]any{enabled, overridesJSON}
	m.settings.SmartCheckEnabled = enabled
	m.settings.SmartCheckOverridesJSON = overridesJSON
	return nil
}

// memPricingWriteRepo 是定价写仓储的内存替身。
type memPricingWriteRepo struct {
	cents *int64
	days  *int64
	err   error
}

func (m *memPricingWriteRepo) SetGlobalPriceCents(_ context.Context, cents int64) error {
	if m.err != nil {
		return m.err
	}
	m.cents = &cents
	return nil
}

func (m *memPricingWriteRepo) SetObservationDays(_ context.Context, days int64) error {
	if m.err != nil {
		return m.err
	}
	m.days = &days
	return nil
}

// ─────────────────────────────────────────────────────────────
// fixture
// ─────────────────────────────────────────────────────────────

// memChannelSecretRepo 是通道凭据仓储的内存替身。
//
// 只保留「当前密文」与写入次数：本域的读路径从不读凭据（响应只回
// `secrets_configured`），替身也不需要能解出明文。
type memChannelSecretRepo struct {
	// rows 是 channelID → 最近一次写入的信封。
	rows map[uint64]memSealedCredential
	// deleted 记录被删除过的 channelID（断言「空对象 = 清除」）。
	deleted []uint64
	err     error
}

// memSealedCredential 是一次凭据写入的落库形态。
type memSealedCredential struct {
	Ciphertext []byte
	KeyID      string
	At         time.Time
	ActorID    uint64
}

func newMemChannelSecretRepo() *memChannelSecretRepo {
	return &memChannelSecretRepo{rows: map[uint64]memSealedCredential{}}
}

func (m *memChannelSecretRepo) UpsertChannelCredentials(
	_ context.Context, channelID uint64,
	ciphertext []byte, keyID string, at time.Time, actorID uint64,
) error {
	if m.err != nil {
		return m.err
	}
	cp := make([]byte, len(ciphertext))
	copy(cp, ciphertext)
	m.rows[channelID] = memSealedCredential{Ciphertext: cp, KeyID: keyID, At: at, ActorID: actorID}
	return nil
}

func (m *memChannelSecretRepo) DeleteChannelCredentials(_ context.Context, channelID uint64) error {
	if m.err != nil {
		return m.err
	}
	delete(m.rows, channelID)
	m.deleted = append(m.deleted, channelID)
	return nil
}

// memCredentialCipher 是凭据加密器的内存替身。
//
// 输出形状模仿真实信封：字节**整体反转**再加前缀。反转足以让「仓储里
// 能不能搜到明文」这条断言有意义（若替身原样透传，测试就测不出
// 「服务层把明文交给了仓储」这个真实缺陷），同时不需要在测试里重放 AES。
type memCredentialCipher struct {
	// keyID 缺省为 "test-kid"；显式设为空串可测「key_id 非法」路径。
	keyID string
	// empty 为真时返回空密文（模拟加密器实现缺陷）。
	empty bool
	err   error
	// got 记录最近一次被加密的明文（断言服务层序列化形状）。
	got []byte
}

func (m *memCredentialCipher) SealChannelCredentials(plaintext []byte) ([]byte, string, error) {
	if m.err != nil {
		return nil, "", m.err
	}
	m.got = append([]byte(nil), plaintext...)
	if m.empty {
		return nil, "test-kid", nil
	}
	keyID := m.keyID
	if keyID == "" && !m.empty {
		keyID = "test-kid"
	}
	sealed := make([]byte, 0, len(plaintext)+5)
	sealed = append(sealed, "seal:"...)
	for i := len(plaintext) - 1; i >= 0; i-- {
		sealed = append(sealed, plaintext[i])
	}
	return sealed, keyID, nil
}

// writeFixture 聚合写路径的全部替身与服务。
type writeFixture struct {
	sigs     *memSignatureWriteRepo
	tpls     *memTemplateWriteRepo
	channels *memChannelWriteRepo
	secrets  *memChannelSecretRepo
	cipher   *memCredentialCipher
	grants   *memGrantRepo
	accounts *memAccountWriteRepo
	pricing  *memPricingWriteRepo
	// guards 是第四批 CRUD 的守卫替身（定义在 client_write_test.go）。
	// 它直接读写本 fixture 的 sigs / tpls，因此种子数据只有一份。
	guards *memClientWriteGuards
	// provider / providerStates 是第五批上游提审的替身（定义在 provider_test.go）。
	//
	// 默认**注入**一个可用的内存驱动：这样既有用例里的「提交审核」维持
	// 「成功」语义。需要测「未接入」的用例调用 `withoutProvider`。
	provider       *memProviderClient
	providerStates *memProviderStates
	svc            *WriteService
	claims         *authz.Claims
	claimsOK       bool
	now            time.Time
	// noSecrets 为真时构造服务**不注入**凭据能力（模拟未配 keyring 的部署）。
	noSecrets bool
	// noGuards 为真时构造服务**不注入**守卫（模拟漏装配，见 client_write.go）。
	noGuards bool
	// noProvider 为真时构造服务**不注入**提审能力（模拟本部署无上游网关）。
	noProvider bool
}

// newWriteFixture 构造一个带默认租户 508 的 fixture。
func newWriteFixture(t *testing.T) *writeFixture {
	t.Helper()
	f := &writeFixture{
		sigs:     newMemSignatureWriteRepo(),
		tpls:     newMemTemplateWriteRepo(),
		channels: newMemChannelWriteRepo(),
		secrets:  newMemChannelSecretRepo(),
		cipher:   &memCredentialCipher{},
		grants:   &memGrantRepo{},
		accounts: newMemAccountWriteRepo(508),
		pricing:  &memPricingWriteRepo{},
		claims:   &authz.Claims{Subject: "508", Type: authz.TypClient},
		claimsOK: true,
		now:      time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC),
	}
	// 守卫直接引用本 fixture 的 sigs / tpls：种子数据只有一份。
	f.guards = &memClientWriteGuards{
		sigs: f.sigs, tpls: f.tpls, bindable: map[uint64]*SignatureBindRecord{},
	}
	// 提审替身同样引用 sigs / tpls：提审读写与 CRUD 看到的是同一份数据。
	f.provider = newMemProviderClient()
	f.providerStates = newMemProviderStates(f.sigs, f.tpls)
	// 既有模板用例都写 signature_id=9001，而本批起模板写会校验签名归属
	// （见 client_write.go）。把 9001 登记进守卫的**夹具签名表**而不是
	// `sigs.rows`：那批用例里存在「遍历 sigs.rows 断言每条签名」的写法
	// （如 TestCreateSignatureSuccess），多塞一行会让它们假失败。
	f.guards.bindable[9001] = &SignatureBindRecord{
		ID: 9001, UserID: 508, Status: SignatureApproved,
	}
	f.svc = f.mustService(t)
	return f
}

// mustService 构造服务（失败即 t.Fatal）。
//
// `noSecrets` 为真时**不注入** Secrets/Cipher：模拟「部署没配 keyring」，
// 此时带 credentials 的请求必须 422 而不是静默丢弃。
func (f *writeFixture) mustService(t *testing.T) *WriteService {
	t.Helper()
	deps := WriteDeps{
		Signatures: f.sigs,
		Templates:  f.tpls,
		Channels:   f.channels,
		Grants:     f.grants,
		Accounts:   f.accounts,
		Pricing:    f.pricing,
		Clock:      func() time.Time { return f.now },
	}
	if !f.noSecrets {
		deps.Secrets = f.secrets
		deps.Cipher = f.cipher
	}
	if !f.noGuards && f.guards != nil {
		deps.Guards = f.guards
	}
	if !f.noProvider {
		deps.Provider = f.provider
		deps.ProviderStates = f.providerStates
	}
	svc, err := NewWriteService(deps)
	if err != nil {
		t.Fatalf("构造 WriteService 失败: %v", err)
	}
	return svc
}

// withoutProvider 切到「本部署没有上游提审网关」的形态（需重建服务）。
func (f *writeFixture) withoutProvider(t *testing.T) *writeFixture {
	t.Helper()
	f.noProvider = true
	f.svc = f.mustService(t)
	return f
}

// withoutSecrets 切到「未配凭据能力」的部署形态（需重建服务）。
func (f *writeFixture) withoutSecrets(t *testing.T) *writeFixture {
	t.Helper()
	f.noSecrets = true
	f.svc = f.mustService(t)
	return f
}

// router 构造只含写路由的 router。
func (f *writeFixture) router(t *testing.T) chi.Router {
	t.Helper()
	h, err := NewWriteHandler(WriteHandlerDeps{
		Service: f.svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			return f.claims, f.claimsOK
		},
	})
	if err != nil {
		t.Fatalf("构造 WriteHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	// sync 两条不在 MountClient 里（见 write_http.go 的说明：apiRoutes 禁改），
	// 测试需要能打到它们，因此显式挂上。
	h.MountClientProviderSync(r)
	h.MountAdmin(r)
	return r
}

// withAdmin 把 fixture 切到管理端身份。
func (f *writeFixture) withAdmin() *writeFixture {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}
	return f
}

// doJSON 发一个 JSON 请求。
func doJSON(t *testing.T, r chi.Router, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// seedSignature 往仓储里放一条签名。
func (f *writeFixture) seedSignature(id, userID uint64, status SignatureStatus) *SignatureWriteRecord {
	rec := &SignatureWriteRecord{
		ID: id, UserID: userID, Name: "测试签名", NormalizedName: "测试签名",
		Status: status, CreatedAt: &f.now,
	}
	f.sigs.rows[id] = rec
	if id >= f.sigs.nextID {
		f.sigs.nextID = id + 1
	}
	return rec
}

// seedTemplate 往仓储里放一条模板。
func (f *writeFixture) seedTemplate(id, userID uint64, status string) *TemplateWriteRecord {
	sigID := uint64(9001)
	rec := &TemplateWriteRecord{
		ID: id, UserID: userID, Name: "测试模板", Scene: "notify",
		Content: "您的验证码是 {code}", Variables: []string{"code"},
		Status: status, SignatureID: &sigID, CreatedAt: &f.now,
	}
	f.tpls.rows[id] = rec
	if id >= f.tpls.nextID {
		f.tpls.nextID = id + 1
	}
	return rec
}

// seedChannel 往仓储里放一条通道。
func (f *writeFixture) seedChannel(id uint64, enabled bool) *ChannelWriteRecord {
	rec := &ChannelWriteRecord{
		ID: id, Code: "aliyun-main", Name: "阿里云主通道",
		Driver: "aliyun", Enabled: enabled, Priority: 10,
	}
	f.channels.channels[id] = rec
	if id >= f.channels.nextCh {
		f.channels.nextCh = id + 1
	}
	return rec
}

// ─────────────────────────────────────────────────────────────
// 签名：成功路径
// ─────────────────────────────────────────────────────────────

// TestCreateSignatureSuccess 新建签名返回 201 + draft + Location。
func TestCreateSignatureSuccess(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures", map[string]any{
		"name": "【我的公司】", "source_type": "enterprise",
		"source_proof": "营业执照 91310000XXX", "remark": "业务通知",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/api/v1/client/sms/signatures/") {
		t.Fatalf("Location 缺失或格式错误：%q", loc)
	}
	var dtoOut signatureDTO
	decodeData(t, rec, &dtoOut)
	dto := dtoOut
	if dto.Status != "draft" {
		t.Fatalf("新建签名状态应为 draft，实际 %q", dto.Status)
	}
	// source_type 往返一致：enterprise → enterprise。
	if dto.SourceType != "enterprise" {
		t.Fatalf("source_type 应回显 enterprise，实际 %q", dto.SourceType)
	}
	// 归一化名去掉了【】。
	for _, row := range f.sigs.rows {
		if row.NormalizedName != "我的公司" {
			t.Fatalf("归一化名应为「我的公司」，实际 %q", row.NormalizedName)
		}
	}
}

// TestCreateSignatureDuplicateName 同名（忽略括号）必须 409。
func TestCreateSignatureDuplicateName(t *testing.T) {
	f := newWriteFixture(t)
	f.sigs.rows[1] = &SignatureWriteRecord{
		ID: 1, UserID: 508, Name: "我的公司", NormalizedName: "我的公司", Status: SignatureDraft,
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures", map[string]any{
		"name": "【我的公司】", "source_type": "app",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("同名应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestCreateSignatureRejectsPreferredChannel 契约有、库里没有的字段必须 422。
func TestCreateSignatureRejectsPreferredChannel(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures", map[string]any{
		"name": "测试", "source_type": "app", "preferred_channel_id": "9",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("preferred_channel_id 应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "preferred_channel_id") {
		t.Fatalf("422 详情应指名字段，实际：%s", rec.Body.String())
	}
}

// TestUpdateSignatureResetsToPending 改内容必须回 pending（C-SMS-004）。
func TestUpdateSignatureResetsToPending(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(10, 508, SignatureApproved)

	rec := doJSON(t, f.router(t), http.MethodPatch, "/client/sms/signatures/10", map[string]any{
		"name": "新名字", "source_type": "website",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	row := f.sigs.rows[10]
	if row.Status != SignaturePending {
		t.Fatalf("改内容后状态应回 pending，实际 %q", row.Status)
	}
	if row.RejectReason != "" || row.ReviewedAt != nil {
		t.Fatalf("审核记录应被清空，实际 reject=%q reviewedAt=%v", row.RejectReason, row.ReviewedAt)
	}
	if row.SignType != "website" {
		t.Fatalf("sign_type 应写 website，实际 %q", row.SignType)
	}
}

// TestUpdateSignatureRejectsOffline 终态 offline 不允许改。
func TestUpdateSignatureRejectsOffline(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(11, 508, SignatureOffline)
	rec := doJSON(t, f.router(t), http.MethodPatch, "/client/sms/signatures/11", map[string]any{
		"name": "改不了", "source_type": "app",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("offline 改内容应 409（契约只声明 409），实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestSubmitSignatureTransitions draft → pending，offline → 拒绝。
func TestSubmitSignatureTransitions(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(20, 508, SignatureDraft)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/20/submit", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("draft 提交应 202，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.sigs.rows[20].Status != SignaturePending {
		t.Fatalf("提交后应为 pending，实际 %q", f.sigs.rows[20].Status)
	}

	// offline 是终态：submit 必须被状态机拒绝。
	f.seedSignature(21, 508, SignatureOffline)
	rec = doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/21/submit", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("offline 提交应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestOfflineSignatureOnlyFromApproved 只有 approved 能下线。
func TestOfflineSignatureOnlyFromApproved(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(30, 508, SignatureApproved)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/30/offline", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("approved 下线应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.sigs.rows[30].Status != SignatureOffline {
		t.Fatalf("下线后应为 offline，实际 %q", f.sigs.rows[30].Status)
	}

	f.seedSignature(31, 508, SignatureDraft)
	rec = doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/31/offline", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("draft 下线应 409（契约只声明 409），实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestDeleteSignatureOnlyDraftOrRejected approved 必须走 offline。
func TestDeleteSignatureOnlyDraftOrRejected(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(40, 508, SignatureDraft)
	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/40", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("draft 删除应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.sigs.rows[40]; ok {
		t.Fatal("draft 删除后行应消失")
	}

	f.seedSignature(41, 508, SignatureApproved)
	rec = doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/41", nil)
	if rec.Code == http.StatusNoContent {
		t.Fatal("approved 不允许删除（必须先 offline）")
	}
}

// TestDeleteSignatureCrossTenant404 他人签名与不存在同形（404）。
func TestDeleteSignatureCrossTenant404(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(50, 999, SignatureDraft) // 属于他人
	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/50", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.sigs.rows[50]; !ok {
		t.Fatal("越权删除不得真的删掉他人签名")
	}
}

// ─────────────────────────────────────────────────────────────
// 签名：管理端审核
// ─────────────────────────────────────────────────────────────

// TestApproveSignatureSuccess pending → approved。
func TestApproveSignatureSuccess(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedSignature(60, 508, SignaturePending)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/signatures/60/approve", map[string]any{"note": "资料齐全"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.sigs.rows[60].Status != SignatureApproved {
		t.Fatalf("审核后应为 approved，实际 %q", f.sigs.rows[60].Status)
	}
}

// TestRejectSignatureRequiresReason 驳回必须带 ≥5 字的原因。
func TestRejectSignatureRequiresReason(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedSignature(61, 508, SignaturePending)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/signatures/61/reject", map[string]any{"reason": "短"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("原因过短应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, f.router(t), http.MethodPost, "/admin/sms/signatures/61/reject",
		map[string]any{"reason": "签名与营业执照不一致"})
	if rec.Code != http.StatusOK {
		t.Fatalf("合法驳回应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.sigs.rows[61].Status != SignatureRejected {
		t.Fatalf("驳回后应为 rejected，实际 %q", f.sigs.rows[61].Status)
	}
}

// TestAdminOfflineSignatureReturns204 强制下线返回 204 且无 body。
func TestAdminOfflineSignatureReturns204(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedSignature(62, 508, SignatureApproved)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/signatures/62/offline",
		map[string]any{"reason": "上游要求撤回"})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 不应带 body，实际 %q", rec.Body.String())
	}
}

// TestApproveSignatureWrongStateConflicts 非 pending 的审核必须 409。
func TestApproveSignatureWrongStateConflicts(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedSignature(63, 508, SignatureDraft)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/signatures/63/approve", map[string]any{})
	if rec.Code != http.StatusConflict {
		t.Fatalf("draft 不能直接 approve，应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// TestCreateTemplateExtractsVariables 创建时解析 `{var}` 并保持顺序。
func TestCreateTemplateExtractsVariables(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "验证码", "content": "您好 {name}，验证码 {code}，{code} 5 分钟内有效",
		"signature_id": "9001", "category": "verification",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var view TemplateView
	decodeData(t, rec, &view)
	if len(view.Variables) != 2 || view.Variables[0] != "name" || view.Variables[1] != "code" {
		t.Fatalf("变量应为 [name code]（去重保序），实际 %v", view.Variables)
	}
	if view.Category != "verification" || view.Status != "draft" {
		t.Fatalf("category/status 映射错误：%q / %q", view.Category, view.Status)
	}
}

// TestUpdateTemplateResetsToPending 改模板内容重置审核态。
func TestUpdateTemplateResetsToPending(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(500, 508, templateStatusApproved)
	rec := doJSON(t, f.router(t), http.MethodPatch, "/client/sms/templates/500", map[string]any{
		"name": "改过的", "content": "新内容 {x}", "signature_id": "9001",
		"category": "notification",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.tpls.rows[500].Status != templateStatusPendingDB {
		t.Fatalf("改内容后应回 pending，实际 %q", f.tpls.rows[500].Status)
	}
}

// TestDeleteTemplateOnlyDraftOrRejected approved 不可删。
func TestDeleteTemplateOnlyDraftOrRejected(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(501, 508, templateStatusRejected)
	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/templates/501", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("rejected 删除应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	f.seedTemplate(502, 508, templateStatusApproved)
	rec = doJSON(t, f.router(t), http.MethodDelete, "/client/sms/templates/502", nil)
	if rec.Code == http.StatusNoContent {
		t.Fatal("approved 模板不允许直接删除")
	}
}

// TestTemplateCrossTenant404 他人模板删除 404。
func TestTemplateCrossTenant404(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(503, 999, templateStatusDraft)
	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/templates/503", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestApproveTemplateSuccess pending → approved。
func TestApproveTemplateSuccess(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedTemplate(504, 508, templateStatusPendingDB)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/templates/504/approve", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.tpls.rows[504].Status != templateStatusApproved {
		t.Fatalf("审核后应为 approved，实际 %q", f.tpls.rows[504].Status)
	}
}

// ─────────────────────────────────────────────────────────────
// 通道
// ─────────────────────────────────────────────────────────────

// TestCreateChannelSuccess 201 + secrets_configured=false。
func TestCreateChannelSuccess(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channels", map[string]any{
		"code": "aliyun-main", "name": "阿里云主通道", "driver": "aliyun",
		"enabled": true, "priority": 10, "endpoint": "https://sms.aliyuncs.com",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var dtoOut channelDTO
	decodeData(t, rec, &dtoOut)
	dto := dtoOut
	if dto.Driver != "aliyun" || !dto.Enabled || dto.SecretsConfigured {
		t.Fatalf("映射错误：driver=%q enabled=%v secrets=%v", dto.Driver, dto.Enabled, dto.SecretsConfigured)
	}
}

// TestCreateChannelRejectsCredentialsWithoutCipher 未配凭据能力 → 422。
//
// 语义要点：这是**部署能力缺失**，不是「凭据非法」。所以必须 422 且
// 明确说明原因，而不能静默丢弃——后者会让运营以为配好了、发信时才失败。
func TestCreateChannelRejectsCredentialsWithoutCipher(t *testing.T) {
	f := newWriteFixture(t).withAdmin().withoutSecrets(t)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channels", map[string]any{
		"code": "tencent", "name": "腾讯云", "driver": "tencent",
		"credentials": map[string]any{"secret_id": "AKIDxxx", "secret_key": "yyyy"},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("credentials 应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if len(f.channels.channels) != 0 {
		t.Fatal("拒绝的请求不得写入任何通道行")
	}
	if !strings.Contains(rec.Body.String(), "credentials") {
		// 断言 reason 指名了字段：只说「参数校验失败」会让调用方
		// 去逐个字段猜。
		t.Fatalf("422 详情应指名 credentials，实际：%s", rec.Body.String())
	}
}

// TestCreateChannelWritesCredentialsSealed 凭据写入 platform_secrets（密文）。
//
// 三条断言缺一不可：
//  1. 响应里 `secrets_configured=true`；
//  2. 响应体**不含**凭据明文（也不含任何键名对应的值）；
//  3. 仓储收到的是密文，且明文确实被交给了加密器（含两个键）。
func TestCreateChannelWritesCredentialsSealed(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channels", map[string]any{
		"code": "aliyun-cred", "name": "阿里云", "driver": "aliyun",
		"credentials": map[string]any{"access_key_id": "AKID-should-not-leak", "access_secret": "s3cr3t"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	for _, leaked := range []string{"AKID-should-not-leak", "s3cr3t", "access_secret"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("响应不得包含凭据内容 %q：%s", leaked, body)
		}
	}

	channelID := f.channels.nextCh - 1
	stored, ok := f.secrets.rows[channelID]
	if !ok {
		t.Fatalf("凭据应写入 channelID=%d，实际写入：%+v", channelID, f.secrets.rows)
	}
	if strings.Contains(string(stored.Ciphertext), "s3cr3t") {
		t.Fatal("仓储里必须是密文，不能含明文")
	}
	if stored.KeyID == "" {
		t.Fatal("key_id 不得为空（platform_secrets.key_id NOT NULL）")
	}
	if stored.At.IsZero() {
		t.Fatal("configured_at 必须写入时钟值")
	}
	// 加密器确实拿到了两个键的 JSON（键序由 encoding/json 决定）。
	if !strings.Contains(string(f.cipher.got), "access_key_id") ||
		!strings.Contains(string(f.cipher.got), "access_secret") {
		t.Fatalf("加密器的明文应含全部凭据键，实际：%s", f.cipher.got)
	}
}

// TestUpdateChannelCredentialsThreeSemantics 缺省不改 / 非空覆盖 / 空对象清除。
func TestUpdateChannelCredentialsThreeSemantics(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(950, true)
	f.secrets.rows[950] = memSealedCredential{Ciphertext: []byte("old-envelope"), KeyID: "old"}

	// 1) 不带 credentials：保留现有凭据。
	rec := doJSON(t, f.router(t), http.MethodPatch, "/admin/sms/channels/950", map[string]any{
		"code": "aliyun-main", "name": "改名", "driver": "aliyun",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.secrets.rows[950]; string(got.Ciphertext) != "old-envelope" {
		t.Fatalf("缺省 credentials 时不得改动凭据，实际 %q", got.Ciphertext)
	}

	// 2) 非空：整体覆盖。
	rec = doJSON(t, f.router(t), http.MethodPatch, "/admin/sms/channels/950", map[string]any{
		"code": "aliyun-main", "name": "改名", "driver": "aliyun",
		"credentials": map[string]any{"token": "new"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.secrets.rows[950]; string(got.Ciphertext) == "old-envelope" {
		t.Fatal("非空 credentials 必须覆盖旧密文")
	}

	// 3) 空对象：清除。
	rec = doJSON(t, f.router(t), http.MethodPatch, "/admin/sms/channels/950", map[string]any{
		"code": "aliyun-main", "name": "改名", "driver": "aliyun",
		"credentials": map[string]any{},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.secrets.rows[950]; ok {
		t.Fatal("空对象 credentials 必须清除凭据")
	}
	if len(f.secrets.deleted) == 0 || f.secrets.deleted[len(f.secrets.deleted)-1] != 950 {
		t.Fatalf("应调用删除且目标是 950，实际：%v", f.secrets.deleted)
	}
}

// TestCreateChannelRollsBackWhenCredentialWriteFails 凭据写失败时不得留下通道行。
//
// 半成品通道比「完全没建成」更糟：运营看到 500 以为没成，重试撞
// uk_code 冲突，而那条没有凭据的通道仍在解析链里。
func TestCreateChannelRollsBackWhenCredentialWriteFails(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.secrets.err = errors.New("platform_secrets down")
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channels", map[string]any{
		"code": "aliyun-rollback", "name": "阿里云", "driver": "aliyun",
		"credentials": map[string]any{"token": "x"},
	})
	if rec.Code < 500 {
		t.Fatalf("凭据写失败应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
	}
	for _, row := range f.channels.channels {
		if row.Code == "aliyun-rollback" {
			t.Fatal("凭据写失败后不得留下通道行（否则重试会撞 uk_code）")
		}
	}
}

// TestChannelCredentialCipherFailuresFail500 加密器异常必须是 5xx 而不是静默成功。
func TestChannelCredentialCipherFailuresFail500(t *testing.T) {
	cases := []struct {
		name  string
		setup func(c *memCredentialCipher)
	}{
		{"加密报错", func(c *memCredentialCipher) { c.err = errors.New("aes down") }},
		{"返回空密文", func(c *memCredentialCipher) { c.empty = true }},
		{"key_id 为空", func(c *memCredentialCipher) { c.keyID = " " }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWriteFixture(t).withAdmin()
			tc.setup(f.cipher)
			rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channels", map[string]any{
				"code": "c-" + tc.name, "name": "n", "driver": "d",
				"credentials": map[string]any{"k": "v"},
			})
			if rec.Code < 500 {
				t.Fatalf("应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
			}
			if len(f.channels.channels) != 0 {
				t.Fatal("加密失败后不得留下通道行")
			}
			if len(f.secrets.rows) != 0 {
				t.Fatal("加密失败后不得写入任何凭据行")
			}
		})
	}
}

// TestDeleteChannelAlsoDeletesCredentials 删通道必须清掉它的凭据。
//
// 否则 `platform_secrets` 留下 owner_id 指向已删通道的孤儿密文，
// 按通道普查的脚本会把它算成「已删通道的残留」。
func TestDeleteChannelAlsoDeletesCredentials(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(960, true)
	f.secrets.rows[960] = memSealedCredential{Ciphertext: []byte("envelope"), KeyID: "k"}
	rec := doJSON(t, f.router(t), http.MethodDelete, "/admin/sms/channels/960", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.secrets.rows[960]; ok {
		t.Fatal("通道删除后凭据必须一并删除")
	}
}

// TestDeleteChannelReferencedConflicts 被路由引用的通道 409。
func TestDeleteChannelReferencedConflicts(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(900, true)
	f.channels.routes[700] = &ChannelRoute{ID: 700, ChannelID: 900, Priority: 10, Enabled: true}
	rec := doJSON(t, f.router(t), http.MethodDelete, "/admin/sms/channels/900", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("被引用应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.channels.channels[900]; !ok {
		t.Fatal("409 时不得删除通道")
	}
}

// TestDeleteChannelSuccess 无引用时可删，返回 204。
func TestDeleteChannelSuccess(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(901, true)
	rec := doJSON(t, f.router(t), http.MethodDelete, "/admin/sms/channels/901", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.channels.channels[901]; ok {
		t.Fatal("删除后通道应消失")
	}
}

// TestUpdateChannelNotFound404 不存在的通道 404。
func TestUpdateChannelNotFound404(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPatch, "/admin/sms/channels/12345", map[string]any{
		"code": "c1", "name": "n", "driver": "d",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 通道路由
// ─────────────────────────────────────────────────────────────

// TestCreateRouteRequiresEnabledChannel 指向停用通道必须 422。
func TestCreateRouteRequiresEnabledChannel(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(902, false) // 停用
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channel_routes", map[string]any{
		"scope": "global", "channel_id": "902", "priority": 10,
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("停用通道应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestCreateRouteTenantRequiresUserID scope=tenant 必须有 user_id。
func TestCreateRouteTenantRequiresUserID(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(903, true)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channel_routes", map[string]any{
		"scope": "tenant", "channel_id": "903", "priority": 10,
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("tenant 缺 user_id 应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestCreateRouteSuccess 201 + scope 派生正确。
func TestCreateRouteSuccess(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(904, true)
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channel_routes", map[string]any{
		"scope": "global", "channel_id": "904", "priority": 10, "category": "verification",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var dtoOut channelRouteDTO
	decodeData(t, rec, &dtoOut)
	dto := dtoOut
	if dto.Scope != "global" || dto.UserID != nil || dto.Category == nil || *dto.Category != "verification" {
		t.Fatalf("映射错误：%+v", dto)
	}
}

// TestDeleteRouteSuccess 204。
func TestDeleteRouteSuccess(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.channels.routes[710] = &ChannelRoute{ID: 710, ChannelID: 904, Priority: 10, Enabled: true}
	rec := doJSON(t, f.router(t), http.MethodDelete, "/admin/sms/channel_routes/710", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 资源包发放
// ─────────────────────────────────────────────────────────────

// TestGrantPackageSuccess 201 + 条数来自仓储。
func TestGrantPackageSuccess(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/accounts/508/package_grants", map[string]any{
		"sku_id": "77", "count": 2, "reason": "新客户赠送体验",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.grants.gotUser != 508 || f.grants.gotInput.SKUID != "77" || f.grants.gotInput.Count != 2 {
		t.Fatalf("发放入参错误：user=%d input=%+v", f.grants.gotUser, f.grants.gotInput)
	}
	var dtoOut packageDTO
	decodeData(t, rec, &dtoOut)
	dto := dtoOut
	if dto.TotalMessages != 1000 || dto.RemainingMessages != 1000 {
		t.Fatalf("条数映射错误：total=%d remaining=%d", dto.TotalMessages, dto.RemainingMessages)
	}
}

// TestGrantPackageSKUNotFound sku 不存在 → 422（不是 404：请求参数不可满足）。
func TestGrantPackageSKUNotFound(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.grants.err = ErrWriteSKUNotFound
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/accounts/508/package_grants", map[string]any{
		"sku_id": "77", "count": 2, "reason": "新客户赠送体验",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("sku 不存在应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestGrantPackageValidatesCount count 越界（0 / 1001）必须 422。
func TestGrantPackageValidatesCount(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	for _, count := range []int{0, 1001} {
		rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/accounts/508/package_grants", map[string]any{
			"sku_id": "77", "count": count, "reason": "新客户赠送体验",
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("count=%d 应 422，实际 %d", count, rec.Code)
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 账户调整
// ─────────────────────────────────────────────────────────────

// TestUpdateAccountRejectsBillingStatus 语义不一致的字段必须 422。
func TestUpdateAccountRejectsBillingStatus(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPatch, "/admin/sms/accounts/508", map[string]any{
		"billing_status": "active",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("billing_status 应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "billing_status") {
		t.Fatalf("422 详情应指名 billing_status，实际：%s", rec.Body.String())
	}
}

// TestUpdateAccountPaygAndPrice 按量开关与单价写入。
func TestUpdateAccountPaygAndPrice(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPatch, "/admin/sms/accounts/508", map[string]any{
		"payg_enabled": true, "price_per_message_cents": 5, "reason": "客户升级",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !f.accounts.payg {
		t.Fatal("payg_enabled 应被写成 true")
	}
	if f.accounts.priceCents != 5 {
		t.Fatalf("单价应写成 5 分，实际 %d", f.accounts.priceCents)
	}
}

// TestUpdateAccountNotFound404 未开通账户 404。
func TestUpdateAccountNotFound404(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPatch, "/admin/sms/accounts/999", map[string]any{
		"payg_enabled": true,
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 设置
// ─────────────────────────────────────────────────────────────

// ─────────────────────────────────────────────────────────────
// 定价
// ─────────────────────────────────────────────────────────────

// TestUpdatePricingRejectsRules rules[] 无落库维度 → 422。
func TestUpdatePricingRejectsRules(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPut, "/admin/sms/pricing", map[string]any{
		"default_price_cents": 5,
		"rules": []map[string]any{
			{"category": "verification", "price_cents": 6},
		},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("rules[] 应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.pricing.cents != nil {
		t.Fatal("被拒绝的请求不得写入任何定价行")
	}
}

// TestUpdatePricingDefaultAndDays 只写默认价与观察期。
func TestUpdatePricingDefaultAndDays(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPut, "/admin/sms/pricing", map[string]any{
		"default_price_cents": 5, "observation_days": 7,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.pricing.cents == nil || *f.pricing.cents != 5 {
		t.Fatalf("默认价未写入：%v", f.pricing.cents)
	}
	if f.pricing.days == nil || *f.pricing.days != 7 {
		t.Fatalf("观察期未写入：%v", f.pricing.days)
	}
}

// TestUpdatePricingEmptyBody422 两个字段都不给必须 422。
func TestUpdatePricingEmptyBody422(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPut, "/admin/sms/pricing", map[string]any{})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("空请求应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 身份：401 / 403
// ─────────────────────────────────────────────────────────────

// TestWriteRequiresIdentity 无 claims → 401。
func TestWriteRequiresIdentity(t *testing.T) {
	f := newWriteFixture(t)
	f.claimsOK = false
	cases := []struct{ method, path string }{
		{http.MethodPost, "/client/sms/signatures"},
		{http.MethodGet, "/client/sms/settings/anti_abuse"},
		{http.MethodPost, "/admin/sms/channels"},
		{http.MethodPut, "/admin/sms/pricing"},
	}
	for _, c := range cases {
		rec := doJSON(t, f.router(t), c.method, c.path, map[string]any{})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 应 401，实际 %d", c.method, c.path, rec.Code)
		}
	}
}

// TestWriteRejectsWrongTokenType 令牌类型不符 → 403。
func TestWriteRejectsWrongTokenType(t *testing.T) {
	// client 令牌打管理端。
	f := newWriteFixture(t) // 默认 client
	rec := doJSON(t, f.router(t), http.MethodPost, "/admin/sms/channels", map[string]any{
		"code": "c1", "name": "n", "driver": "d",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("client 打管理端应 403，实际 %d：%s", rec.Code, rec.Body.String())
	}

	// admin 令牌打会员端。
	f2 := newWriteFixture(t).withAdmin()
	rec = doJSON(t, f2.router(t), http.MethodPost, "/client/sms/signatures", map[string]any{
		"name": "x", "source_type": "app",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin 打会员端应 403，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 仓储故障：500（不得被误映射成 404）
// ─────────────────────────────────────────────────────────────

// TestWriteRepositoryFailureIs500 仓储故障必须是 5xx。
//
// 把故障映射成 404 会让集成商以为「数据丢了」，并在错误的排查方向上
// 消耗时间；500 才是诚实的信号。
func TestWriteRepositoryFailureIs500(t *testing.T) {
	f := newWriteFixture(t)
	f.sigs.err = errors.New("db down")
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures", map[string]any{
		"name": "测试", "source_type": "app",
	})
	if rec.Code < 500 {
		t.Fatalf("仓储故障应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
	}

	f2 := newWriteFixture(t).withAdmin()
	f2.channels.err = errors.New("db down")
	rec = doJSON(t, f2.router(t), http.MethodPost, "/admin/sms/channels", map[string]any{
		"code": "c1", "name": "n", "driver": "d",
	})
	if rec.Code < 500 {
		t.Fatalf("通道仓储故障应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 纯函数：状态机、归一化、变量解析、编号
// ─────────────────────────────────────────────────────────────

// TestSignatureTransitionsTable 状态迁移表逐条断言。
func TestSignatureTransitionsTable(t *testing.T) {
	cases := []struct {
		action string
		from   SignatureStatus
		ok     bool
	}{
		{"submit", SignatureDraft, true},
		{"submit", SignatureRejected, true},
		{"submit", SignatureOffline, false},
		{"submit", SignatureApproved, false},
		{"client_offline", SignatureApproved, true},
		{"client_offline", SignaturePending, false},
		{"approve", SignaturePending, true},
		{"approve", SignatureApproved, false},
		{"reject", SignaturePending, true},
		{"delete", SignatureDraft, true},
		{"delete", SignatureRejected, true},
		{"delete", SignatureApproved, false},
		{"delete", SignaturePending, false},
		{"update_content", SignatureApproved, true},
		{"update_content", SignatureOffline, false},
	}
	for _, c := range cases {
		_, err := allowSignatureTransition(signatureTransitions, c.action, c.from)
		if c.ok && err != nil {
			t.Errorf("%s from %s 应允许，实际拒绝: %v", c.action, c.from, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s from %s 应拒绝，实际允许", c.action, c.from)
		}
	}
	// 未登记的动作必须是 500（实现缺陷），不是 404/409。
	if _, err := allowSignatureTransition(signatureTransitions, "nope", SignatureDraft); errs.As(err) == nil {
		t.Fatal("未登记动作应返回 *errs.Error")
	}
}

// TestNormalizeSignatureName 括号与空白全部去掉。
func TestNormalizeSignatureName(t *testing.T) {
	cases := map[string]string{
		"【我的公司】":     "我的公司",
		"〖测试〗 〔x〕":   "测试x",
		"[A] (B)  C": "ABC",
		"  空格  全去  ": "空格全去",
	}
	for in, want := range cases {
		if got := NormalizeSignatureName(in); got != want {
			t.Errorf("%q → %q，期望 %q", in, got, want)
		}
	}
}

// TestExtractTemplateVariables 变量解析：去重保序、拒绝非法名。
func TestExtractTemplateVariables(t *testing.T) {
	got := ExtractTemplateVariables("您好 {name}，验证码 {code}，{code} 有效；{1bad} {中文} {a_b2} {} {}")
	want := []string{"name", "code", "a_b2"}
	if len(got) != len(want) {
		t.Fatalf("变量数不符：got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个变量不符：got %v want %v", i, got, want)
		}
	}
	// 空内容返回空切片（不是 nil）。
	if v := ExtractTemplateVariables("无变量"); v == nil || len(v) != 0 {
		t.Fatalf("无变量应返回空切片，实际 %v", v)
	}
}

// TestNewSmsPackageNo 编号前缀/长度/熵源故障兜底。
func TestNewSmsPackageNo(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 34, 56, 0, time.UTC)
	no, err := newSmsPackageNo(now, func(b []byte) error {
		copy(b, []byte{0xDE, 0xAD, 0xBE, 0xEF})
		return nil
	})
	if err != nil {
		t.Fatalf("生成编号失败: %v", err)
	}
	if no != "SP20261121123456DEADBEEF" {
		t.Fatalf("编号格式错误：%q", no)
	}
	// 熵源故障：仍返回可用的编号（纳秒补位），不 panic、不返回空串。
	fallback, err := newSmsPackageNo(now, func([]byte) error { return errors.New("熵源故障") })
	if err != nil || fallback == "" || !strings.HasPrefix(fallback, "SP20261121123456U") {
		t.Fatalf("熵源故障兜底错误：%q err=%v", fallback, err)
	}
}

// TestSignatureSourceTypeRoundTrip source_type 往返一致（brand → other → brand）。
func TestSignatureSourceTypeRoundTrip(t *testing.T) {
	for _, st := range []string{"enterprise", "website", "app", "brand"} {
		ch, sg := signatureColumns(st)
		sig := &Signature{ChannelType: ch, SignType: sg}
		if got := signatureSourceType(sig); got != st {
			t.Errorf("%s 往返变成 %s（channel=%q sign=%q）", st, got, ch, sg)
		}
	}
}

// TestWriteServiceRejectsNilDeps 构造器 fail-closed。
func TestWriteServiceRejectsNilDeps(t *testing.T) {
	if _, err := NewWriteService(WriteDeps{}); err == nil {
		t.Fatal("全 nil 依赖必须拒绝构造")
	}
	m := newMemSignatureWriteRepo()
	if _, err := NewWriteService(WriteDeps{Signatures: m}); err == nil {
		t.Fatal("缺其余依赖必须拒绝构造")
	}
}

// TestWriteHandlerRejectsNilDeps handler 构造器 fail-closed。
func TestWriteHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewWriteHandler(WriteHandlerDeps{}); err == nil {
		t.Fatal("nil 依赖必须拒绝构造")
	}
}

// ── 审核写入上游签名 ID（2026-11-26 缺陷修复）────────────────────────────

// TestAdminApproveSignaturePersistsProviderSignID 审核通过必须落库上游 ID。
//
// 背景：`sms_signatures.provider_sign_id` 的列注释写着「审核通过后回填」，
// 但原实现只改 status 不动该列。结果是签名显示「已通过」，发送时却因
// 上游信息为空被拒——**审核通过仍发不出短信**。
func TestAdminApproveSignaturePersistsProviderSignID(t *testing.T) {
	const upID = "SIG_UPSTREAM_9001"
	row := &SignatureWriteRecord{
		ID: 1, UserID: 7, Status: SignaturePending,
		Name: "【示例】", NormalizedName: "示例",
	}
	repo := newMemSignatureWriteRepo(row)
	svc := newAuditTestService(t, repo)

	if _, err := svc.AdminDecideSignature(context.Background(), 1, "approve", "", upID, 99); err != nil {
		t.Fatalf("AdminDecideSignature: %v", err)
	}
	if repo.lastApprovedProviderSignID != upID {
		t.Errorf("传给仓储的上游 ID = %q，期望 %q", repo.lastApprovedProviderSignID, upID)
	}
	if repo.rows[1].ProviderSignID != upID {
		t.Errorf("上游 ID 未落库，实际 %q", repo.rows[1].ProviderSignID)
	}
}

// TestAdminApproveSignatureKeepsExistingProviderSignID 不带 ID 的审核不得抹掉已有值。
//
// 上游同步可能先于人工审核写了 provider_sign_id；此时若审核请求不带 ID，
// 直接赋值会把已同步的 ID 清空，签名立刻变成「不可发送」。
func TestAdminApproveSignatureKeepsExistingProviderSignID(t *testing.T) {
	const upID = "SIG_SYNCED_FIRST"
	row := &SignatureWriteRecord{
		ID: 2, UserID: 7, Status: SignaturePending,
		Name: "【示例】", NormalizedName: "示例", ProviderSignID: upID,
	}
	repo := newMemSignatureWriteRepo(row)
	svc := newAuditTestService(t, repo)

	if _, err := svc.AdminDecideSignature(context.Background(), 2, "approve", "", "", 99); err != nil {
		t.Fatalf("AdminDecideSignature: %v", err)
	}
	if repo.rows[2].ProviderSignID != upID {
		t.Errorf("已有的上游 ID 被抹掉：%q", repo.rows[2].ProviderSignID)
	}
}

// TestAdminRejectSignatureIgnoresProviderSignID 驳回不写入上游 ID。
func TestAdminRejectSignatureIgnoresProviderSignID(t *testing.T) {
	row := &SignatureWriteRecord{
		ID: 3, UserID: 7, Status: SignaturePending,
		Name: "【示例】", NormalizedName: "示例",
	}
	repo := newMemSignatureWriteRepo(row)
	svc := newAuditTestService(t, repo)

	if _, err := svc.AdminDecideSignature(context.Background(), 3, "reject", "资质材料不完整", "SHOULD_NOT_WRITE", 99); err != nil {
		t.Fatalf("AdminDecideSignature: %v", err)
	}
	if repo.rows[3].ProviderSignID == "SHOULD_NOT_WRITE" {
		t.Error("驳回不应写入上游签名 ID")
	}
}

// newAuditTestService 构造一个只关心签名审核的写服务（其余依赖用内存替身）。
func newAuditTestService(t *testing.T, sigs SignatureWriteRepository) *WriteService {
	t.Helper()
	svc, err := NewWriteService(WriteDeps{
		Signatures: sigs,
		Templates:  newMemTemplateWriteRepo(),
		Channels:   newMemChannelWriteRepo(),
		Grants:     &memGrantRepo{},
		Accounts:   newMemAccountWriteRepo(7),
		Pricing:    &memPricingWriteRepo{},
		Guards:     nilRecordGuards{},
		Clock:      func() time.Time { return timeZero },
	})
	if err != nil {
		t.Fatalf("构造写服务失败: %v", err)
	}
	return svc
}
