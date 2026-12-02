// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	BindChallengeTTL = 15 * time.Minute
	BindTokenPrefix  = "bind_"
	bindTokenBytes   = 24
	dbTimeLayout     = "2006-01-02 15:04:05.000000"
)

var (
	ErrInvalidBindChallenge = errors.New("绑定令牌无效或已过期")
	ErrBindReceiptRequired  = errors.New("请先在 Telegram 中选择要接入的频道或群组")
	ErrNotChatAdmin         = errors.New("Telegram 账号没有绑定该频道或群组的管理员权限")
	ErrBotNotReady          = errors.New("主机器人尚不是该频道或群组的管理员")
	ErrInvalidBindChat      = errors.New("Telegram 返回的会话与选择不匹配")
	botUsernamePattern      = regexp.MustCompile(`^[A-Za-z0-9_]{5,32}$`)
)

type BindChallenge struct {
	Token     string    `json:"token"`
	DeepLink  string    `json:"deep_link"`
	ExpiresAt time.Time `json:"expires_at"`
}

// BindPicker describes the private Telegram reply keyboard for this challenge.
// The negative of RequestID is reserved for the channel button.
type BindPicker struct {
	CustomBot     bool `json:"custom_bot,omitempty"`
	TenantID      string
	RequestID     int32
	TenantName    string
	CommunityName string
	Locale        string
	Selected      bool
}

type VerifiedChat struct {
	Type     tenant.ChatType
	Title    string
	Username string
	Creator  bool
}

type ChatBindVerifier interface {
	VerifyChat(ctx context.Context, chatID, telegramUserID int64) (VerifiedChat, error)
}

type OnboardingService struct {
	repo             *Repository
	admitManagedChat func(context.Context, *database.TenantTx) error
	afterBind        func(context.Context, *database.TenantTx, *tenant.ManagedChat) error
}

func NewOnboardingService(repo *Repository) *OnboardingService {
	return &OnboardingService{repo: repo}
}

// WithManagedChatAdmission returns a WebUI service with an in-transaction quota check.
func (o *OnboardingService) WithManagedChatAdmission(check func(context.Context, *database.TenantTx) error) *OnboardingService {
	copy := *o
	copy.admitManagedChat = check
	return &copy
}

func (o *OnboardingService) WithChatBinding(after func(context.Context, *database.TenantTx, *tenant.ManagedChat) error) *OnboardingService {
	copy := *o
	if o.afterBind == nil {
		copy.afterBind = after
	} else if after != nil {
		copy.afterBind = func(ctx context.Context, tx *database.TenantTx, chat *tenant.ManagedChat) error {
			if err := o.afterBind(ctx, tx, chat); err != nil {
				return err
			}
			return after(ctx, tx, chat)
		}
	}
	return &copy
}

func (o *OnboardingService) CreateBindChallenge(ctx context.Context, communityID string, botID int64, botUsername string) (*BindChallenge, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if botID <= 0 || !botUsernamePattern.MatchString(botUsername) {
		return nil, ErrBotNotReady
	}
	if tc.ActorID == "" {
		return nil, ErrInvalidBindChallenge
	}

	now := time.Now().UTC()
	nowStr := now.Format(dbTimeLayout)
	expires := now.Add(BindChallengeTTL)
	if _, err := o.repo.scoped.ExecContext(ctx,
		`DELETE FROM chat_bind_challenges WHERE tenant_id = ? AND expires_at <= ?`,
		tc.TenantID, nowStr,
	); err != nil {
		return nil, err
	}

	// Request IDs must be unique per Bot while their challenges are live.
	for range 3 {
		var raw [bindTokenBytes + 4]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, err
		}
		pickerID := int32(binary.BigEndian.Uint32(raw[bindTokenBytes:]) & math.MaxInt32)
		if pickerID == 0 {
			continue
		}
		token := base64.RawURLEncoding.EncodeToString(raw[:bindTokenBytes])
		digest := sha256.Sum256([]byte(token))
		res, err := o.repo.scoped.ExecContext(ctx, `
			INSERT INTO chat_bind_challenges (challenge_hash, tenant_id, community_id, actor_id, bot_id, picker_id, expires_at)
			SELECT ?, c.tenant_id, c.id, ?, ?, ?, ?
			FROM communities c JOIN tenants t ON t.id = c.tenant_id
			WHERE c.tenant_id = ? AND c.id = ? AND t.status = 'active'
		`, digest[:], tc.ActorID, botID, pickerID, expires.Format(dbTimeLayout), tc.TenantID, communityID)
		if isDuplicateKey(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if affected == 0 {
			return nil, ErrNotFound
		}
		return &BindChallenge{
			Token: token, ExpiresAt: expires,
			DeepLink: "https://t.me/" + botUsername + "?start=" + BindTokenPrefix + token,
		}, nil
	}
	return nil, errors.New("未能分配 Telegram 会话选择请求")
}

// OpenPicker claims the one-time link for the real user behind an incoming
// private Bot message. Only this Telegram user can subsequently share a chat.
func (o *OnboardingService) OpenPicker(ctx context.Context, botID, telegramUserID int64, token string) (BindPicker, error) {
	digest, ok := bindDigest(token)
	if !ok || botID <= 0 || telegramUserID <= 0 {
		return BindPicker{}, ErrInvalidBindChallenge
	}
	now := time.Now().UTC().Format(dbTimeLayout)
	var picker BindPicker
	var tenantID string
	var claimedBy sql.NullInt64
	expected, _ := tenant.FromContext(ctx)
	// Platform routing derives the tenant from the token digest and Bot account.
	err := o.repo.platform.Raw().QueryRowContext(ctx, `
		SELECT b.tenant_id, b.picker_id, t.name, c.name, t.default_locale,
		       b.telegram_user_id, b.telegram_chat_id IS NOT NULL
		FROM chat_bind_challenges b
		JOIN tenants t ON t.id = b.tenant_id
		JOIN communities c ON c.tenant_id = b.tenant_id AND c.id = b.community_id
		WHERE b.challenge_hash = ? AND b.bot_id = ? AND b.expires_at > ? AND t.status = 'active' AND (?='' OR b.tenant_id=?)
		  AND NOT EXISTS (
			SELECT 1 FROM user_identities ui
			WHERE ui.user_id = b.actor_id AND ui.provider = 'telegram_oidc' AND ui.subject <> ?
		  )
	`, digest[:], botID, now, expected.TenantID, expected.TenantID, strconv.FormatInt(telegramUserID, 10)).Scan(
		&tenantID, &picker.RequestID, &picker.TenantName, &picker.CommunityName, &picker.Locale,
		&claimedBy, &picker.Selected,
	)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && claimedBy.Valid && claimedBy.Int64 != telegramUserID) {
		return BindPicker{}, ErrInvalidBindChallenge
	}
	picker.TenantID = tenantID
	if err != nil || claimedBy.Valid {
		return picker, err
	}

	scopedCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tenantID})
	res, err := o.repo.scoped.ExecContext(scopedCtx, `
		UPDATE chat_bind_challenges SET telegram_user_id = ?
		WHERE tenant_id = ? AND challenge_hash = ? AND bot_id = ? AND telegram_user_id IS NULL AND expires_at > ?
	`, telegramUserID, tenantID, digest[:], botID, time.Now().UTC().Format(dbTimeLayout))
	if err != nil {
		return BindPicker{}, err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return BindPicker{}, ErrInvalidBindChallenge
	}
	return picker, err
}

// RecordChatSelection accepts only a Bot-side chat picker service event for
// the original Bot account and Telegram user. The first selection is immutable.
func (o *OnboardingService) RecordChatSelection(ctx context.Context, botID, telegramUserID int64, requestID int32, chatID int64) (bool, error) {
	if botID <= 0 || telegramUserID <= 0 || chatID >= 0 || requestID == 0 || requestID == math.MinInt32 {
		return false, ErrInvalidBindChat
	}
	isChannel := requestID < 0
	if isChannel {
		requestID = -requestID
	}
	now := time.Now().UTC().Format(dbTimeLayout)
	expected, _ := tenant.FromContext(ctx)
	var tenantID string
	err := o.repo.platform.Raw().QueryRowContext(ctx, `
		SELECT tenant_id FROM chat_bind_challenges
		WHERE bot_id = ? AND picker_id = ? AND telegram_user_id = ? AND telegram_chat_id IS NULL AND expires_at > ? AND (?='' OR tenant_id=?)
	`, botID, requestID, telegramUserID, now, expected.TenantID, expected.TenantID).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	scopedCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tenantID})
	res, err := o.repo.scoped.ExecContext(scopedCtx, `
		UPDATE chat_bind_challenges SET telegram_chat_id = ?, is_channel = ?
		WHERE tenant_id = ? AND bot_id = ? AND picker_id = ? AND telegram_user_id = ?
		  AND telegram_chat_id IS NULL AND expires_at > ?
	`, chatID, isChannel, tenantID, botID, requestID, telegramUserID, time.Now().UTC().Format(dbTimeLayout))
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	return affected == 1, err
}

type bindReceipt struct {
	userID        sql.NullInt64
	chatID        sql.NullInt64
	isChannel     bool
	managedChatID sql.NullString
}

// VerifyAndBindChat rechecks live permissions before atomically completing
// the challenge and claiming the globally unique Telegram chat ID.
func (o *OnboardingService) VerifyAndBindChat(ctx context.Context, communityID, token string, botID int64, verifier ChatBindVerifier) (*tenant.ManagedChat, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	digest, ok := bindDigest(token)
	if !ok || tc.ActorID == "" || botID <= 0 {
		return nil, ErrInvalidBindChallenge
	}
	receipt, err := o.loadReceipt(ctx, tc, communityID, digest[:], botID)
	if err != nil {
		return nil, err
	}
	if receipt.managedChatID.Valid {
		return o.completedManagedChat(ctx, receipt.managedChatID.String)
	}
	if !receipt.userID.Valid || !receipt.chatID.Valid {
		return nil, ErrBindReceiptRequired
	}
	if verifier == nil {
		return nil, ErrBotNotReady
	}
	info, err := verifier.VerifyChat(ctx, receipt.chatID.Int64, receipt.userID.Int64)
	if err != nil {
		return nil, err
	}
	if receipt.isChannel {
		if info.Type != tenant.ChatTypeChannel {
			return nil, ErrInvalidBindChat
		}
	} else if info.Type != tenant.ChatTypeGroup && info.Type != tenant.ChatTypeSupergroup {
		return nil, ErrInvalidBindChat
	}

	chat := newManagedChat(tc.TenantID, communityID, receipt.chatID.Int64, info.Type, info.Title, info.Username)
	now := chat.CreatedAt.Format(dbTimeLayout)
	err = o.repo.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE chat_bind_challenges SET managed_chat_id = ?
			WHERE tenant_id = ? AND community_id = ? AND actor_id = ? AND challenge_hash = ? AND bot_id = ?
			  AND managed_chat_id IS NULL AND expires_at > ?
		`, chat.ID, tc.TenantID, communityID, tc.ActorID, digest[:], botID, now)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return ErrInvalidBindChallenge
		}
		if o.admitManagedChat != nil {
			if err := o.admitManagedChat(ctx, tx); err != nil {
				return err
			}
		}
		if err := insertManagedChat(ctx, tx, chat); err != nil {
			return err
		}
		if o.afterBind != nil {
			return o.afterBind(ctx, tx, chat)
		}
		return nil
	})
	if errors.Is(err, ErrInvalidBindChallenge) {
		// A concurrent confirmation may have completed while Telegram was queried.
		latest, readErr := o.loadReceipt(ctx, tc, communityID, digest[:], botID)
		if readErr != nil {
			return nil, readErr
		}
		if latest.managedChatID.Valid {
			return o.completedManagedChat(ctx, latest.managedChatID.String)
		}
	}
	if err != nil {
		return nil, err
	}
	return chat, nil
}

func (o *OnboardingService) completedManagedChat(ctx context.Context, id string) (*tenant.ManagedChat, error) {
	chat, err := o.repo.GetManagedChat(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrInvalidBindChallenge
	}
	return chat, err
}

func (o *OnboardingService) loadReceipt(ctx context.Context, tc tenant.Context, communityID string, digest []byte, botID int64) (bindReceipt, error) {
	row, err := o.repo.scoped.QueryRowContext(ctx, `
		SELECT telegram_user_id, telegram_chat_id, is_channel, managed_chat_id
		FROM chat_bind_challenges
		WHERE tenant_id = ? AND community_id = ? AND actor_id = ? AND challenge_hash = ? AND bot_id = ? AND expires_at > ?
	`, tc.TenantID, communityID, tc.ActorID, digest, botID, time.Now().UTC().Format(dbTimeLayout))
	var receipt bindReceipt
	if err != nil {
		return receipt, err
	}
	err = row.Scan(&receipt.userID, &receipt.chatID, &receipt.isChannel, &receipt.managedChatID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrInvalidBindChallenge
	}
	return receipt, err
}

func bindDigest(token string) ([sha256.Size]byte, bool) {
	token = strings.TrimPrefix(strings.TrimSpace(token), BindTokenPrefix)
	if len(token) != base64.RawURLEncoding.EncodedLen(bindTokenBytes) {
		return [sha256.Size]byte{}, false
	}
	if _, err := base64.RawURLEncoding.DecodeString(token); err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256([]byte(token)), true
}
