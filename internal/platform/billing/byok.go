// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const byokResourceType = "ai_byok_credential"

// CredentialModels reads the catalog of a tenant's existing BYOK provider.
func (b *BYOKStore) CredentialModels(ctx context.Context, credentialID string) ([]string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	_, base, key, _, err := b.resolve(ctx, credentialID)
	if err != nil {
		return nil, err
	}
	policy := b.OutboundMode(tc.TenantID)
	base, err = netpolicy.ValidateBYOKEndpoint(base, policy)
	if err != nil {
		return nil, err
	}
	client := netpolicy.NewBYOKHTTPClient(policy, llm.DefaultResponseHdrTimeout, nil)
	defer client.CloseIdleConnections()
	return llm.ListModels(ctx, base, key, client)
}

var (
	// ErrBYOKNotFound 表示当前租户作用域内未找到该 BYOK 凭据。
	ErrBYOKNotFound = errors.New("BYOK 凭据不存在")
)

// BYOKCredential 表示返回给前端的脱敏 BYOK 凭据摘要（绝不返回明文 API Key）。
type BYOKCredential struct {
	ID            string    `json:"id"`
	TenantID      string    `json:"tenant_id"`
	Name          string    `json:"name"`
	Provider      string    `json:"provider"`
	BaseURL       string    `json:"base_url"`
	KeyHint       string    `json:"key_hint"`
	ContextWindow int       `json:"context_window"`
	Enabled       bool      `json:"enabled"`
	CreatedAt     time.Time `json:"created_at"`
}

// BYOKStore 管理租户自有 AI 凭据：
//   - 写入前强制按部署模式（saas / self_hosted）执行 netpolicy.ValidateBYOKEndpoint 防 SSRF；
//   - API Key 经 AES-256-GCM 信封加密存储（AAD 绑定 tenant_id + resource_type + cred_id 防跨租户密文重放）。
type BYOKStore struct {
	scoped     *database.ScopedDB
	keyRing    *crypto.KeyRing
	deployMode netpolicy.DeployMode
	nowFn      func() time.Time
}

// NewBYOKStore 构造租户 BYOK 凭据加密存储。
func NewBYOKStore(scoped *database.ScopedDB, keyRing *crypto.KeyRing, deployMode netpolicy.DeployMode) *BYOKStore {
	if deployMode == "" {
		deployMode = netpolicy.DeployModeSelfHosted
	}
	return &BYOKStore{
		scoped:     scoped,
		keyRing:    keyRing,
		deployMode: deployMode,
		nowFn:      func() time.Time { return time.Now().UTC() },
	}
}

// OutboundMode permits intranet models only for the self-hosted deployment's own tenant.
// Invited tenants always share the public-only SaaS egress policy.
func (b *BYOKStore) OutboundMode(tenantID string) netpolicy.DeployMode {
	if tenantID == tenant.DefaultTenantID && b.deployMode == netpolicy.DeployModeSelfHosted {
		return netpolicy.DeployModeSelfHosted
	}
	return netpolicy.DeployModeSaaS
}

// SaveCredential 校验端点 SSRF 策略、信封加密 API Key 并存入当前租户作用域。
func (b *BYOKStore) SaveCredential(ctx context.Context, name, provider, baseURL, rawAPIKey string, contextWindow int) (*BYOKCredential, error) {
	tenantID, err := b.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	if b.keyRing == nil {
		return nil, errors.New("信封加密密钥环未配置，拒绝明文持久化 BYOK API Key")
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return nil, errors.New("凭据名称长度必须为 1~64 字符")
	}
	provider = strings.TrimSpace(provider)
	if provider == "" {
		provider = "openai_compatible"
	}
	cleanURL, err := netpolicy.ValidateBYOKEndpoint(baseURL, b.OutboundMode(tenantID))
	if err != nil {
		return nil, fmt.Errorf("BYOK 端点校验失败: %w", err)
	}
	rawAPIKey = strings.TrimSpace(rawAPIKey)
	if rawAPIKey == "" {
		return nil, errors.New("API Key 不能为空")
	}
	if contextWindow <= 0 {
		contextWindow = 128000
	}

	credID := database.NewUUIDv7Hex()
	scope := crypto.AADScope{TenantID: tenantID, ResourceType: byokResourceType, ResourceID: credID}
	env, err := b.keyRing.Encrypt([]byte(rawAPIKey), scope)
	if err != nil {
		return nil, fmt.Errorf("信封加密 BYOK API Key 失败: %w", err)
	}
	encJSON, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}

	hint := maskAPIKeyHint(rawAPIKey)
	now := b.nowFn()
	nowStr := now.Format("2006-01-02 15:04:05.000000")

	if _, err := b.scoped.ExecContext(ctx, `
		INSERT INTO ai_byok_credentials
			(id, tenant_id, name, provider, base_url, encrypted_api_key, key_hint, context_window, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, TRUE, ?, ?)
	`, credID, tenantID, name, provider, cleanURL, string(encJSON), hint, contextWindow, nowStr, nowStr); err != nil {
		return nil, fmt.Errorf("保存 BYOK 凭据失败: %w", err)
	}

	return &BYOKCredential{
		ID:            credID,
		TenantID:      tenantID,
		Name:          name,
		Provider:      provider,
		BaseURL:       cleanURL,
		KeyHint:       hint,
		ContextWindow: contextWindow,
		Enabled:       true,
		CreatedAt:     now,
	}, nil
}

// ListCredentials 列出当前租户已配置的脱敏 BYOK 凭据。
func (b *BYOKStore) ListCredentials(ctx context.Context) ([]BYOKCredential, error) {
	tenantID, err := b.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := b.scoped.QueryContext(ctx, `
		SELECT id, tenant_id, name, provider, base_url, key_hint, context_window, enabled, CAST(created_at AS CHAR)
		FROM ai_byok_credentials
		WHERE tenant_id = ?
		ORDER BY created_at DESC
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []BYOKCredential
	for rows.Next() {
		var c BYOKCredential
		var createdRaw string
		if err := rows.Scan(&c.ID, &c.TenantID, &c.Name, &c.Provider, &c.BaseURL, &c.KeyHint, &c.ContextWindow, &c.Enabled, &createdRaw); err != nil {
			return nil, err
		}
		if t, ok := parseDBTime(createdRaw); ok {
			c.CreatedAt = t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ResolveDecryptedCredential 按租户作用域与 AAD 校验解密凭据（仅供后端推理调用，严禁返回给前端）。
func (b *BYOKStore) ResolveDecryptedCredential(ctx context.Context, credID string) (baseURL, apiKey string, contextWindow int, err error) {
	_, baseURL, apiKey, contextWindow, err = b.resolve(ctx, credID)
	return
}

func (b *BYOKStore) resolve(ctx context.Context, credID string) (provider, baseURL, apiKey string, contextWindow int, err error) {
	tenantID, err := b.scoped.TenantID(ctx)
	if err != nil {
		return "", "", "", 0, err
	}
	if b.keyRing == nil {
		return "", "", "", 0, errors.New("信封加密密钥环未配置")
	}
	row, err := b.scoped.QueryRowContext(ctx, `
		SELECT provider, base_url, encrypted_api_key, context_window, enabled
		FROM ai_byok_credentials
		WHERE tenant_id = ? AND id = ?
	`, tenantID, strings.TrimSpace(credID))
	if err != nil {
		return "", "", "", 0, err
	}
	var encRaw string
	var enabled bool
	if err := row.Scan(&provider, &baseURL, &encRaw, &contextWindow, &enabled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", 0, ErrBYOKNotFound
		}
		return "", "", "", 0, err
	}
	if !enabled {
		return "", "", "", 0, ErrBYOKNotFound
	}
	var env crypto.Envelope
	if err := json.Unmarshal([]byte(encRaw), &env); err != nil {
		return "", "", "", 0, fmt.Errorf("解析 BYOK 密文信封失败: %w", err)
	}
	scope := crypto.AADScope{TenantID: tenantID, ResourceType: byokResourceType, ResourceID: strings.TrimSpace(credID)}
	plain, err := b.keyRing.Decrypt(&env, scope)
	if err != nil {
		return "", "", "", 0, fmt.Errorf("解密 BYOK 凭据失败: %w", err)
	}
	return provider, baseURL, string(plain), contextWindow, nil
}

// DeleteCredential 删除当前租户拥有的指定 BYOK 凭据。
func (b *BYOKStore) DeleteCredential(ctx context.Context, credID string) error {
	tenantID, err := b.scoped.TenantID(ctx)
	if err != nil {
		return err
	}
	res, err := b.scoped.ExecContext(ctx, `
		DELETE FROM ai_byok_credentials WHERE tenant_id = ? AND id = ?
	`, tenantID, strings.TrimSpace(credID))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrBYOKNotFound
	}
	return nil
}

// maskAPIKeyHint 生成返回给前端的密钥摘要。
// 仅当密钥足够长、暴露首尾 4 位后剩余部分仍不可枚举时才显示首尾；短密钥一律只返回掩码，
// 否则 9~12 位的密钥会直接泄露其中 8 位。
func maskAPIKeyHint(raw string) string {
	const minLenToShowEnds = 16
	n := len(raw)
	if n < minLenToShowEnds {
		return "****"
	}
	return raw[:4] + "****" + raw[n-4:]
}
