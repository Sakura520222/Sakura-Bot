// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func openTestDB(t *testing.T) *database.PlatformDB {
	t.Helper()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })

	for _, ddl := range []string{
		`CREATE TABLE tenants (
			id TEXT PRIMARY KEY, slug TEXT UNIQUE NOT NULL, name TEXT NOT NULL,
			status TEXT NOT NULL, default_locale TEXT NOT NULL, timezone TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE communities (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL,
			name TEXT NOT NULL, locale TEXT NOT NULL, telegram_admin_sync_policy TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(tenant_id, slug)
		)`,
		`CREATE TABLE managed_chats (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, community_id TEXT NOT NULL,
			telegram_chat_id INTEGER NOT NULL UNIQUE, chat_type TEXT NOT NULL,
			title TEXT NOT NULL, username TEXT NULL, enabled INTEGER NOT NULL,
			verified_at TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE chat_bind_challenges (
			challenge_hash BLOB PRIMARY KEY, tenant_id TEXT NOT NULL, community_id TEXT NOT NULL,
			actor_id TEXT NOT NULL, bot_id INTEGER NOT NULL, picker_id INTEGER NOT NULL,
			telegram_user_id INTEGER, telegram_chat_id INTEGER, is_channel BOOLEAN NOT NULL DEFAULT FALSE,
			managed_chat_id TEXT, expires_at TEXT NOT NULL, UNIQUE (bot_id, picker_id)
		)`,
		`CREATE TABLE platform_users (id TEXT PRIMARY KEY, username TEXT, display_name TEXT)`,
		`CREATE TABLE user_identities (id TEXT PRIMARY KEY, user_id TEXT, provider TEXT, subject TEXT)`,
	} {
		if _, err := raw.Exec(ddl); err != nil {
			t.Fatalf("初始化测试表失败: %v", err)
		}
	}
	return database.NewPlatformDB(raw)
}

type bindVerifierFunc func(context.Context, int64, int64) (VerifiedChat, error)

func (fn bindVerifierFunc) VerifyChat(ctx context.Context, chatID, userID int64) (VerifiedChat, error) {
	return fn(ctx, chatID, userID)
}

func TestBotFirstOnboardingAntiHijack(t *testing.T) {
	testBotFirstOnboarding(t, openTestDB(t))
}

func testBotFirstOnboarding(t *testing.T, platformDB *database.PlatformDB) {
	t.Helper()
	const botID int64 = 123456
	const ownerA int64 = 5001
	const ownerB int64 = 6001
	const channelID int64 = -1001125107539
	repo := NewRepository(platformDB)
	web := NewOnboardingService(repo)
	bot := NewOnboardingService(NewRepository(platformDB))
	ctx := t.Context()
	newTenant := func(slug, actorID string) (context.Context, string) {
		t.Helper()
		tnt, community, err := repo.CreateTenant(ctx, slug, slug, "zh-CN", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		return tenant.WithContext(ctx, tenant.Context{TenantID: tnt.ID, ActorID: actorID}), community.ID
	}
	ctxA, communityA := newTenant("alpha", database.NewUUIDv7Hex())
	ctxB, communityB := newTenant("beta", database.NewUUIDv7Hex())
	tcA, _ := tenant.FromContext(ctxA)
	if _, err := platformDB.Raw().ExecContext(ctx, `
		INSERT INTO platform_users (id, username, display_name) VALUES (?, 'owner-a', 'Owner A')
	`, tcA.ActorID); err != nil {
		t.Fatal(err)
	}
	if _, err := platformDB.Raw().ExecContext(ctx, `
		INSERT INTO user_identities (id, user_id, provider, subject)
		VALUES (?, ?, 'telegram_oidc', '5001')
	`, database.NewUUIDv7Hex(), tcA.ActorID); err != nil {
		t.Fatal(err)
	}
	create := func(ctx context.Context, communityID string) string {
		t.Helper()
		challenge, err := web.CreateBindChallenge(ctx, communityID, botID, "SakuraMainBot")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(challenge.DeepLink, "https://t.me/SakuraMainBot?start=bind_") {
			t.Fatal("expected a private bot link")
		}
		return challenge.Token
	}
	valid := bindVerifierFunc(func(_ context.Context, chatID, actor int64) (VerifiedChat, error) {
		if chatID != channelID || (actor != ownerA && actor != ownerB) {
			t.Errorf("unexpected proof: chat=%d actor=%d", chatID, actor)
		}
		return VerifiedChat{Type: tenant.ChatTypeChannel, Title: "Tech Channel", Username: "@tech"}, nil
	})
	tokenA := create(ctxA, communityA)
	if _, err := web.VerifyAndBindChat(ctxA, communityA, tokenA, botID, valid); !errors.Is(err, ErrBindReceiptRequired) {
		t.Fatalf("missing receipt: %v", err)
	}
	wrongActor := tenant.WithContext(ctx, tenant.Context{TenantID: tcA.TenantID, ActorID: "another-admin"})
	for _, attempt := range []struct {
		ctx         context.Context
		communityID string
		botID       int64
	}{{ctxB, communityB, botID}, {wrongActor, communityA, botID}, {ctxA, communityB, botID}, {ctxA, communityA, botID + 1}} {
		if _, err := web.VerifyAndBindChat(attempt.ctx, attempt.communityID, tokenA, attempt.botID, valid); !errors.Is(err, ErrInvalidBindChallenge) {
			t.Fatalf("token accepted outside its scope: %v", err)
		}
	}
	if _, err := bot.OpenPicker(ctx, botID, ownerB, tokenA); !errors.Is(err, ErrInvalidBindChallenge) {
		t.Fatalf("linked Telegram identity was not enforced: %v", err)
	}
	confirm := func(token string, telegramUser int64) {
		t.Helper()
		picker, err := bot.OpenPicker(ctx, botID, telegramUser, BindTokenPrefix+token)
		if err != nil {
			t.Fatal(err)
		}
		for _, attempt := range []struct{ bot, sender int64 }{{botID + 1, telegramUser}, {botID, telegramUser + 1}} {
			if recorded, err := bot.RecordChatSelection(ctx, attempt.bot, attempt.sender, -picker.RequestID, channelID); err != nil || recorded {
				t.Fatalf("invalid bot/sender accepted: recorded=%v err=%v", recorded, err)
			}
		}
		if recorded, err := bot.RecordChatSelection(ctx, botID, telegramUser, -picker.RequestID, channelID); err != nil || !recorded {
			t.Fatalf("could not save Telegram selection: recorded=%v err=%v", recorded, err)
		}
		if recorded, err := bot.RecordChatSelection(ctx, botID, telegramUser, -picker.RequestID, channelID-1); err != nil || recorded {
			t.Fatalf("original receipt was overwritten: recorded=%v err=%v", recorded, err)
		}
	}
	confirm(tokenA, ownerA)
	for _, want := range []error{ErrNotChatAdmin, ErrBotNotReady} {
		rejected := bindVerifierFunc(func(context.Context, int64, int64) (VerifiedChat, error) {
			return VerifiedChat{}, want
		})
		if _, err := web.VerifyAndBindChat(ctxA, communityA, tokenA, botID, rejected); !errors.Is(err, want) {
			t.Fatalf("current Telegram permissions were not enforced: %v", err)
		}
	}

	tokenB := create(ctxB, communityB)
	confirm(tokenB, ownerB)
	results := make(chan error, 2)
	var start sync.WaitGroup
	start.Add(1)
	for _, attempt := range []struct {
		ctx         context.Context
		communityID string
		token       string
	}{{ctxA, communityA, tokenA}, {ctxB, communityB, tokenB}} {
		go func() {
			start.Wait()
			_, err := web.VerifyAndBindChat(attempt.ctx, attempt.communityID, attempt.token, botID, valid)
			results <- err
		}()
	}
	start.Done()
	first, second := <-results, <-results
	if first == nil {
		first, second = second, first
	}
	if !errors.Is(first, ErrChatAlreadyBound) || second != nil {
		t.Fatalf("concurrent claims: %v and %v", first, second)
	}
	for _, attempt := range []struct {
		ctx         context.Context
		communityID string
		token       string
	}{{ctxA, communityA, tokenA}, {ctxB, communityB, tokenB}} {
		chats, err := repo.ListManagedChats(attempt.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(chats) == 1 {
			chat, err := web.VerifyAndBindChat(attempt.ctx, attempt.communityID, attempt.token, botID, nil)
			if err != nil || chat.ID != chats[0].ID || chat.TelegramChatID != channelID {
				t.Fatalf("repeat confirmation did not return the original result: %v", err)
			}
		} else if _, err := web.VerifyAndBindChat(attempt.ctx, attempt.communityID, attempt.token, botID, valid); !errors.Is(err, ErrChatAlreadyBound) {
			t.Fatalf("failed claim was marked complete: %v", err)
		}
	}
	owned, err := repo.ResolveChatOwner(ctx, channelID)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx, otherCtx, completed := ctxA, ctxB, tokenA
	if owned.CommunityID == communityB {
		ownerCtx, otherCtx, completed = ctxB, ctxA, tokenB
	}
	if err := repo.RemoveManagedChat(otherCtx, owned.CommunityID, owned.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant cancellation was not blocked: %v", err)
	}
	if err := repo.RemoveManagedChat(ownerCtx, owned.CommunityID, owned.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := web.VerifyAndBindChat(ownerCtx, owned.CommunityID, completed, botID, valid); !errors.Is(err, ErrInvalidBindChallenge) {
		t.Fatalf("old completed receipt should not restore the binding: %v", err)
	}
	fresh := create(ctxA, communityA)
	confirm(fresh, ownerA)
	if _, err := web.VerifyAndBindChat(ctxA, communityA, fresh, botID, valid); err != nil {
		t.Fatalf("fresh challenge could not bind the released channel: %v", err)
	}
	expired := create(ctxA, communityA)
	digest, _ := bindDigest(expired)
	if _, err := platformDB.Raw().ExecContext(ctx, `UPDATE chat_bind_challenges SET expires_at = '2026-01-01 00:00:00' WHERE tenant_id = ? AND challenge_hash = ?`, tcA.TenantID, digest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.OpenPicker(ctx, botID, ownerA, expired); !errors.Is(err, ErrInvalidBindChallenge) {
		t.Fatalf("expired challenge accepted: %v", err)
	}
}
