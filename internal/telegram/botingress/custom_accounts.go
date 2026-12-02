// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/redis/go-redis/v9"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

var (
	ErrCustomUnavailable = errors.New("租户自有 Bot 服务尚未配置")
	ErrCustomDenied      = errors.New("需要此租户的管理员权限")
	ErrCustomToken       = errors.New("Bot Token 无效或与该账号不匹配")
	ErrCustomConflict    = errors.New("该 Bot 已登记或为平台保留账号")
	ErrCustomInactive    = errors.New("自有 Bot 不存在或未启用")
	customTokenRE        = regexp.MustCompile(`^[1-9][0-9]{0,18}:[a-zA-Z0-9_-]{1,200}$`)
	customRouteRE        = regexp.MustCompile(`^custom-([a-f0-9]{32})-([1-9][0-9]{0,17})$`)
)

type CustomAccount struct {
	AppealUpdatesVersion int    `json:"-"`
	LastError            string `json:"last_error,omitempty"`
	NextRetry            int64  `json:"next_retry,omitempty"`
	ID                   string `json:"id"`
	BotID                int64  `json:"bot_id"`
	Username             string `json:"username"`
	DisplayName          string `json:"display_name"`
	Status               string `json:"status"`
	Generation           int64  `json:"generation"`
}

type customRecord struct {
	CustomAccount
	tenantID      string
	sealed        sql.NullString
	registeredURL string
}

type credentials struct {
	Token  string `json:"token"`
	Secret string `json:"secret"`
}

type CustomAccounts struct {
	appealLegacyDefault bool
	redisClient         *redis.Client
	db                  *database.PlatformDB
	dialect             database.Dialect
	keys                *crypto.KeyRing
	api                 *tg.DirectBotAPI
	billing             *billing.Service
	origin              string
	reserved            map[int64]bool
	logger              *slog.Logger
}

// OpenCustomAccounts uses an explicit deployment KEK. An unconfigured instance keeps
// serving its existing main Bot and console.
func OpenCustomAccounts(cfg *config.Config, db *database.PlatformDB, dialect database.Dialect, api *tg.DirectBotAPI, bill *billing.Service, logger *slog.Logger) (*CustomAccounts, error) {
	if cfg == nil || cfg.Env == nil || !cfg.IsSaaSMode() {
		return nil, nil
	}
	origin := strings.TrimSpace(cfg.Env.Get("CUSTOM_BOT_WEBHOOK_ORIGIN"))
	if origin == "" {
		if endpoint := strings.TrimSpace(cfg.Env.Get("TELEGRAM_WEBHOOK_PUBLIC_URL")); endpoint != "" {
			u, err := url.Parse(endpoint)
			if err != nil || u.Path != "/webhooks/telegram/bot/main" {
				return nil, ErrCustomUnavailable
			}
			origin = u.Scheme + "://" + u.Host
		}
	}
	key := strings.TrimSpace(cfg.Env.Get(config.KeyMasterKEK))
	if origin == "" || key == "" {
		return nil, nil
	}
	u, err := url.Parse(origin)
	if err != nil || len(origin) > 400 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return nil, errors.New("CUSTOM_BOT_WEBHOOK_ORIGIN must be an HTTPS origin")
	}
	keys, err := crypto.ParseKEKFromEnv(key)
	if err != nil {
		return nil, errors.New("invalid Custom Bot KEK")
	}
	if logger == nil {
		logger = slog.Default()
	}
	reserved := map[int64]bool{}
	for _, token := range []string{cfg.TelegramBotToken(), cfg.QABotToken(), cfg.Env.Get("HOSTED_ASSISTANT_BOT_TOKEN")} {
		if id, ok := tg.BotIDFromToken(token); ok {
			reserved[id] = true
		}
	}
	return &CustomAccounts{db: db, dialect: dialect, keys: keys, api: api.ForAccount(opmetrics.Custom), billing: bill, origin: u.Scheme + "://" + u.Host, reserved: reserved, logger: logger, appealLegacyDefault: cfg.InPlaceSaaS()}, nil
}

const customColumns = "c.id,c.bot_id,c.username,c.display_name,c.status,c.generation,c.tenant_id,c.credential,c.registered_url,c.appeal_updates_v"

func readCustom(row *sql.Row) (customRecord, error) {
	var record customRecord
	err := row.Scan(&record.ID, &record.BotID, &record.Username, &record.DisplayName, &record.Status, &record.Generation, &record.tenantID, &record.sealed, &record.registeredURL, &record.AppealUpdatesVersion)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrCustomInactive
	}
	return record, err
}
func (m *CustomAccounts) lockSuffix() string {
	if m.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}
func (rec customRecord) scope() crypto.AADScope {
	return crypto.AADScope{TenantID: rec.tenantID, ResourceType: "tenant_custom_bot", ResourceID: rec.ID + "/" + strconv.FormatInt(rec.Generation, 10)}
}
func (rec customRecord) queueKey() string { return "custom-" + rec.ID }
func (rec customRecord) route() string {
	return rec.queueKey() + "-" + strconv.FormatInt(rec.Generation, 10)
}

func (m *CustomAccounts) decrypt(rec customRecord) (credentials, error) {
	var e crypto.Envelope
	var v credentials
	if !rec.sealed.Valid || json.Unmarshal([]byte(rec.sealed.String), &e) != nil {
		return v, ErrCustomUnavailable
	}
	plain, err := m.keys.Decrypt(&e, rec.scope())
	if err != nil || json.Unmarshal(plain, &v) != nil || v.Secret == "" || !customTokenRE.MatchString(v.Token) {
		return credentials{}, ErrCustomUnavailable
	}
	return v, nil
}

func (m *CustomAccounts) writable(ctx context.Context, tx *sql.Tx, tc tenant.Context) error {
	var role string
	err := tx.QueryRowContext(ctx, `SELECT m.role FROM tenant_members m JOIN platform_users u ON u.id=m.user_id JOIN tenants t ON t.id=m.tenant_id
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND t.status='active' AND u.status='active'`+m.lockSuffix(), tc.TenantID, tc.ActorID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) || err == nil && role != tenant.RoleTenantOwner && role != tenant.RoleTenantAdmin {
		return ErrCustomDenied
	}
	return err
}

func (m *CustomAccounts) List(ctx context.Context, activeOnly bool) ([]CustomAccount, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	q := `SELECT id,bot_id,username,display_name,status,generation,last_error,next_retry,appeal_updates_v FROM tenant_custom_bots WHERE tenant_id=?`
	if activeOnly {
		if err := m.allowed(ctx, tc.TenantID); err != nil {
			if planEnded(err) {
				return []CustomAccount{}, nil
			}
			return nil, err
		}
		q += " AND status='active'"
	}
	rows, err := m.db.Raw().QueryContext(ctx, q+" ORDER BY id", tc.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []CustomAccount{}
	for rows.Next() {
		var a CustomAccount
		if err := rows.Scan(&a.ID, &a.BotID, &a.Username, &a.DisplayName, &a.Status, &a.Generation, &a.LastError, &a.NextRetry, &a.AppealUpdatesVersion); err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	return result, rows.Err()
}

func (m *CustomAccounts) Configure(ctx context.Context, id, token string, expected int64) (CustomAccount, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return CustomAccount{}, err
	}
	token = strings.TrimSpace(token)
	botID, ok := tg.BotIDFromToken(token)
	if !ok || !customTokenRE.MatchString(token) {
		return CustomAccount{}, ErrCustomToken
	}
	if m.reserved[botID] {
		return CustomAccount{}, ErrCustomConflict
	}
	if m.billing == nil {
		return CustomAccount{}, ErrCustomUnavailable
	}
	if err := m.billing.CheckResourceEntitlement(ctx, "custom_bot", 1); err != nil {
		return CustomAccount{}, err
	}
	if id != "" {
		var expected int64
		if err := m.db.Raw().QueryRowContext(ctx, `SELECT bot_id FROM tenant_custom_bots WHERE tenant_id=? AND id=?`, tc.TenantID, id).Scan(&expected); errors.Is(err, sql.ErrNoRows) {
			return CustomAccount{}, ErrCustomInactive
		} else if err != nil {
			return CustomAccount{}, err
		}
		if expected != botID {
			return CustomAccount{}, ErrCustomToken
		}
	}
	me, err := m.api.GetMe(ctx, token)
	if err != nil {
		var apiErr *tg.BotAPIError
		if errors.As(err, &apiErr) && (apiErr.ErrorCode == 401 || apiErr.ErrorCode == 404) {
			return CustomAccount{}, ErrCustomToken
		}
		return CustomAccount{}, ErrCustomUnavailable
	}
	if me == nil || !me.IsBot || me.ID != botID || me.Username == "" {
		return CustomAccount{}, ErrCustomToken
	}
	tx, err := m.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return CustomAccount{}, err
	}
	defer tx.Rollback()
	if err := m.billing.AdmitTeamResource(ctx, tx, "custom_bot"); err != nil {
		return CustomAccount{}, err
	}
	if err := m.writable(ctx, tx, tc); err != nil {
		return CustomAccount{}, err
	}
	create := id == ""
	r := customRecord{CustomAccount: CustomAccount{ID: id, BotID: botID, Username: me.Username, DisplayName: me.FirstName, Generation: 1, Status: "pending"}, tenantID: tc.TenantID}
	if create {
		r.ID = database.NewUUIDv7Hex()
	} else {
		var previous int64
		if err := tx.QueryRowContext(ctx, `SELECT generation FROM tenant_custom_bots WHERE tenant_id=? AND id=? AND bot_id=?`+m.lockSuffix(), tc.TenantID, id, botID).Scan(&previous); err != nil {
			return CustomAccount{}, err
		}
		if previous != expected {
			return CustomAccount{}, ErrCustomConflict
		}
		r.Generation = previous + 1
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return CustomAccount{}, err
	}
	plain, _ := json.Marshal(credentials{Token: token, Secret: base64.RawURLEncoding.EncodeToString(raw[:])})
	e, err := m.keys.Encrypt(plain, r.scope())
	if err != nil {
		return CustomAccount{}, err
	}
	sealed, err := json.Marshal(e)
	if err != nil {
		return CustomAccount{}, err
	}
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO tenant_custom_bots (id,tenant_id,bot_id,username,display_name,generation,status,credential,next_retry,updated_at) VALUES(?,?,?,?,?,?,'pending',?,0,?)`, r.ID, tc.TenantID, botID, me.Username, me.FirstName, r.Generation, string(sealed), now)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE tenant_custom_bots SET username=?,display_name=?,generation=?,status='pending',credential=?,next_retry=0,last_error='',updated_at=?,appeal_updates_v=0 WHERE tenant_id=? AND id=? AND bot_id=?`, me.Username, me.FirstName, r.Generation, string(sealed), now, tc.TenantID, id, botID)
	}
	if err != nil {
		var duplicate *mysql.MySQLError
		if errors.As(err, &duplicate) && duplicate.Number == 1062 || strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return CustomAccount{}, ErrCustomConflict
		}
		return CustomAccount{}, err
	}
	if err := tx.Commit(); err != nil {
		return CustomAccount{}, err
	}
	return r.CustomAccount, nil
}

func (m *CustomAccounts) Disable(ctx context.Context, id string, expected int64) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	tx, err := m.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := m.writable(ctx, tx, tc); err != nil {
		return err
	}
	r, err := readCustom(tx.QueryRowContext(ctx, "SELECT "+customColumns+" FROM tenant_custom_bots c WHERE c.tenant_id=? AND c.id=?"+m.lockSuffix(), tc.TenantID, id))
	if err != nil {
		return err
	}
	if expected != r.Generation {
		return ErrCustomConflict
	}
	if r.Status == "disabled" || r.Status == "disabling" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tenant_custom_bots SET status='disabling',next_retry=0,last_error='' WHERE tenant_id=? AND id=?`, tc.TenantID, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status=CASE WHEN status='sending' THEN 'unknown' ELSE 'expired' END,payload='',lease_id='' WHERE account_id=? AND bot_id=? AND tenant_id=? AND status IN ('pending','working','sending','failed')`, r.queueKey(), r.BotID, tc.TenantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_bind_challenges WHERE tenant_id=? AND bot_id=? AND managed_chat_id IS NULL`, tc.TenantID, r.BotID); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *CustomAccounts) Binding(ctx context.Context, id string) (CustomAccount, string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return CustomAccount{}, "", err
	}
	record, err := readCustom(m.db.Raw().QueryRowContext(ctx, "SELECT "+customColumns+" FROM tenant_custom_bots c WHERE c.tenant_id=? AND c.id=? AND c.status='active'", tc.TenantID, id))
	if err != nil {
		return CustomAccount{}, "", err
	}
	if err := m.allowed(ctx, tc.TenantID); err != nil {
		return CustomAccount{}, "", err
	}
	v, err := m.decrypt(record)
	return record.CustomAccount, v.Token, err
}

func (m *CustomAccounts) Attach(a CustomAccount) func(context.Context, *database.TenantTx, *tenant.ManagedChat) error {
	return func(ctx context.Context, tx *database.TenantTx, chat *tenant.ManagedChat) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO custom_bot_chat_bindings (tenant_id,managed_chat_id,account_id)
			SELECT tenant_id,?,id FROM tenant_custom_bots WHERE tenant_id=? AND id=? AND bot_id=? AND generation=? AND status='active'`, chat.ID, tx.TenantID(), a.ID, a.BotID, a.Generation)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrCustomInactive
		}
		return nil
	}
}

func (m *CustomAccounts) runtime(rec customRecord, v credentials) *Runtime {
	repo := tenantstore.NewRepository(m.db)
	return &Runtime{redisClient: m.redisClient, customOwner: rec.tenantID, customGeneration: rec.Generation, account: rec.queueKey(), token: v.Token, botID: rec.BotID, secret: v.Secret, db: m.db, dialect: m.dialect,
		guard: managedguard.New(m.db.Scoped(), m.dialect), appealLegacyDefault: m.appealLegacyDefault,
		customAppealReady: rec.Status == "active" && rec.AppealUpdatesVersion >= 1,
		repo:              repo, onboarding: tenantstore.NewOnboardingService(repo), api: m.api, logger: m.logger, now: time.Now, wake: make(chan struct{}, 1)}
}

func (m *CustomAccounts) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := customRouteRE.FindStringSubmatch(r.PathValue("account_id"))
	if parts == nil || r.Header.Get(botapi.HeaderSecretToken) == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	record, err := readCustom(m.db.Raw().QueryRowContext(r.Context(), "SELECT "+customColumns+" FROM tenant_custom_bots c JOIN tenants t ON t.id=c.tenant_id WHERE c.id=? AND c.generation=? AND c.status IN ('pending','active') AND t.status='active'", parts[1], parts[2]))
	if errors.Is(err, ErrCustomInactive) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	v, err := m.decrypt(record)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	runtime := m.runtime(record, v)
	handler := botapi.NewWebhookHandler(func(context.Context, string) (string, bool, error) { return v.Secret, true, nil }, func(ctx context.Context, _ string, id int64, b json.RawMessage) error {
		if err := m.allowed(ctx, record.tenantID); err != nil {
			if planEnded(err) {
				return nil
			}
			return err
		}
		return runtime.enqueue(ctx, runtime.account, id, b)
	})
	handler.ServeHTTP(w, r)
}
