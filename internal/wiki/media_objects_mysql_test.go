// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package wiki

import (
	"bytes"
	"database/sql"
	"errors"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLWikiObjectMigration(t *testing.T) {
	s := isolatedWikiStore(t)
	ctx := t.Context()
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "media-" + NewID()
	if _, err := runner.Apply(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	local, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	assets := mediaassets.New(s.DB, database.DialectMySQL, local, "local", nil)
	if err := s.UseMedia(assets, "mirror"); err != nil {
		t.Fatal(err)
	}
	ch, err := s.RegisterChannel(ctx, ChannelEntity{ID: 910003, Title: "Synthetic images", Username: "fixture_media", Broadcast: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultWikiConfig()
	cfg.Enabled = true
	cfg.Public = true
	if err := s.ConfigureChannel(ctx, ch.ID, cfg, "fixture"); err != nil {
		t.Fatal(err)
	}
	seedPublishedWikiPage(t, s, ch.ID, "Fixtures", "text", 101)
	png := []byte("\x89PNG\r\n\x1a\nsynthetic-image-bytes")
	digest := mediaassets.Digest(png)
	if _, err := s.SetCover(ctx, ch.ID, digest, png, "fixture"); err != nil {
		t.Fatal(err)
	}
	accounts := NewAccountService(s)
	var user string
	tg := TelegramIdentity{Subject: []byte("fixture"), TelegramID: 9876, DisplayName: "Wiki reader"}
	if _, err := accounts.CompleteLogin(ctx, tg, png, "image/png", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT id FROM wiki_users WHERE telegram_id=?`, tg.TelegramID).Scan(&user); err != nil {
		t.Fatal(err)
	}
	checkCover := func() {
		t.Helper()
		got, data, err := s.GetPublicCover(ctx, ch.ID, digest)
		if err != nil || got != digest || !bytes.Equal(data, png) {
			t.Fatalf("cover digest %q bytes %d err %v", got, len(data), err)
		}
	}
	checkAvatar := func(public bool, want bool) {
		t.Helper()
		data, mime, err := accounts.GetUserAvatar(ctx, user, public)
		if err != nil || want && (!bytes.Equal(data, png) || mime != "image/png") || !want && len(data) != 0 {
			t.Fatalf("avatar public %v bytes %d %v", public, len(data), err)
		}
	}
	checkCover()
	checkAvatar(false, true)
	checkAvatar(true, false)
	sweep := func() {
		t.Helper()
		if _, err := s.SweepWikiMedia(ctx, map[string]string{}); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	var count int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM wiki_media_refs WHERE tenant_id=?`, tenant.DefaultTenantID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("mirror refs %d %v", count, err)
	}
	var key string
	if err := s.DB.QueryRowContext(ctx, `SELECT o.object_id FROM media_objects o JOIN wiki_media_refs r ON r.asset_id=o.id AND r.tenant_id=o.tenant_id WHERE r.module='wiki-cover' AND r.source_id=?`, ch.ID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	defaultCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID})
	if err := local.Delete(defaultCtx, mediaassets.WikiCover, key); err != nil {
		t.Fatal(err)
	}
	checkCover() // BLOB remains usable while the object store copy is missing.
	if err := s.syncImage(ctx, mediaJob{mediaassets.WikiCover, ch.ID}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.UseMedia(assets, "object"); err != nil {
		t.Fatal(err)
	}
	sweep()
	blobSize := func(q, key string) int {
		t.Helper()
		var n int
		if err := s.DB.QueryRowContext(ctx, q, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if blobSize(`SELECT OCTET_LENGTH(image) FROM wiki_channel_covers WHERE channel_id=?`, ch.ID) != 0 || blobSize(`SELECT OCTET_LENGTH(avatar) FROM wiki_users WHERE id=?`, user) != 0 {
		t.Fatal("BLOB cutover was not completed")
	}
	checkCover()
	checkAvatar(false, true)
	checkAvatar(true, false)
	if _, err := s.DB.ExecContext(ctx, `UPDATE wiki_users SET show_avatar=TRUE,anonymous_contributions=FALSE WHERE id=?`, user); err != nil {
		t.Fatal(err)
	}
	checkAvatar(true, true)
	if _, err := s.DB.ExecContext(ctx, `UPDATE wiki_users SET show_avatar=FALSE WHERE id=?`, user); err != nil {
		t.Fatal(err)
	}
	checkAvatar(true, false)
	if err := s.UseMedia(assets, "restore"); err != nil {
		t.Fatal(err)
	}
	sweep()
	if blobSize(`SELECT OCTET_LENGTH(image) FROM wiki_channel_covers WHERE channel_id=?`, ch.ID) != len(png) || blobSize(`SELECT OCTET_LENGTH(avatar) FROM wiki_users WHERE id=?`, user) != len(png) {
		t.Fatal("legacy rollback image missing")
	}
	progress, err := s.MediaProgress(ctx)
	if err != nil || !progress.LegacyBlobsReady || progress.Mode != "restore" {
		t.Fatalf("restore status %+v %v", progress, err)
	}
	legacy := NewStore(s.DB)
	if _, data, err := legacy.GetPublicCover(ctx, ch.ID, digest); err != nil || !bytes.Equal(data, png) {
		t.Fatal("previous binary cannot read restored cover")
	}
	if _, err := s.SetCover(ctx, ch.ID, "", nil, "fixture"); err != nil {
		t.Fatal(err)
	}
	sweep()
	if _, data, err := s.GetPublicCover(ctx, ch.ID, digest); err != nil || data != nil {
		t.Fatalf("removed cover remains reachable %v", err)
	}
	err = s.DB.QueryRowContext(ctx, `SELECT asset_id FROM wiki_media_refs WHERE tenant_id=? AND module='wiki-cover' AND source_id=?`, tenant.DefaultTenantID, ch.ID).Scan(&key)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("orphan reference retained %v", err)
	}
}

func TestMySQLCommunityMediaQuota(t *testing.T) {
	s := isolatedWikiStore(t)
	ctx := t.Context()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "quota-" + NewID()
	if _, err := runner.Apply(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE plans SET entitlements=JSON_SET(entitlements,'$.storage_mb',1) WHERE code='free'`); err != nil {
		t.Fatal(err)
	}
	local, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(s.DB)
	assets := mediaassets.New(s.DB, database.DialectMySQL, local, "local", billing.NewService(pdb, database.DialectMySQL))
	c := tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("fixture", "en-US"))
	data := make([]byte, 600_000)
	copy(data, []byte("\x89PNG\r\n\x1a\n"))
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := assets.Upload(c, tenant.DefaultCommunityID, NewID(), "quota.png", data)
			results <- err
		}()
	}
	var success, denied int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			success++
		case errors.Is(err, billing.ErrEntitlementExceeded):
			denied++
		default:
			t.Fatal(err)
		}
	}
	if success != 1 || denied != 1 {
		t.Fatalf("quota expected one winner; admitted %d denied %d", success, denied)
	}
}
