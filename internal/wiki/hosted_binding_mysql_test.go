package wiki

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLOriginalWikiBindingVisibility(t *testing.T) {
	ctx := t.Context()
	s := isolatedWikiStore(t)
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	migrations, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	migrations.LockName = "wiki-binding-" + NewID()
	if _, err := migrations.Apply(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\n"), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(env, configPath)
	if err := cfg.Init(); err != nil {
		t.Fatal(err)
	}
	embedded := NewRuntime(s, cfg, nil)
	if embedded.IsHostedHTTP() || !s.hostedOriginal {
		t.Fatal("embedded SaaS must enforce the original scope while retaining its native runtime")
	}
	hosted, err := NewHostedHTTPRuntime(ctx, NewStore(s.DB), cfg, tenantstore.ExpandLegacyOnConnection)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := s.RegisterChannel(ctx, ChannelEntity{ID: 910005, Title: "Binding fixture", Username: "binding_fixture", Broadcast: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	settings := DefaultWikiConfig()
	settings.Enabled, settings.Public = true, true
	if err := s.ConfigureChannel(ctx, ch.ID, settings, "fixture"); err != nil {
		t.Fatal(err)
	}
	seedPublishedWikiPage(t, s, ch.ID, "Fixtures", "text", 101)
	png := []byte("\x89PNG\r\n\x1a\nsynthetic binding fixture")
	digest := mediaassets.Digest(png)
	if _, err := s.SetCover(ctx, ch.ID, digest, png, "fixture"); err != nil {
		t.Fatal(err)
	}
	tid, cid := tenant.DefaultTenantID, tenant.DefaultCommunityID
	const peer int64 = -1000000910005
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	assertVisible := func(want bool) {
		t.Helper()
		for _, rt := range []*Runtime{embedded, hosted} {
			directory, err := rt.Reader.Channels(ctx)
			if err != nil || (len(directory) == 1) != want {
				t.Fatalf("directory visible=%v want=%v err=%v", len(directory) == 1, want, err)
			}
			card, err := rt.Reader.Channel(ctx, "binding_fixture", true)
			if err != nil || (card != nil) != want {
				t.Fatalf("alias visible=%v want=%v err=%v", card != nil, want, err)
			}
			_, image, err := rt.Store.GetPublicCover(ctx, ch.ID, digest)
			if err != nil || bytes.Equal(image, png) != want {
				t.Fatalf("cover visible=%v want=%v err=%v", bytes.Equal(image, png), want, err)
			}
		}
		ok, err := OriginalHostedChannelEnabled(ctx, s.DB, ch.ID)
		if err != nil || ok != want {
			t.Fatalf("legacy eligibility=%v want=%v err=%v", ok, want, err)
		}
	}
	assertVisible(true) // Genuine historical record, no Telegram or managed asset column yet.
	exec("UPDATE wiki_channels SET telegram_chat_id=? WHERE id=?", peer, ch.ID)
	assertVisible(true) // V33 identified the peer before any binding existed.
	asset := NewID()
	exec("INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id,chat_type) VALUES(?,?,?,?,'channel')", asset, tid, cid, peer)
	exec("UPDATE wiki_channels SET managed_chat_id=? WHERE id=?", asset, ch.ID)
	assertVisible(true) // Warm both directory caches and the cover path.
	exec("UPDATE managed_chats SET enabled=FALSE WHERE id=?", asset)
	assertVisible(false)
	exec("UPDATE managed_chats SET enabled=TRUE WHERE id=?", asset)
	exec("UPDATE wiki_channels SET telegram_chat_id=? WHERE id=?", peer-1, ch.ID)
	assertVisible(false)
	exec("UPDATE wiki_channels SET telegram_chat_id=? WHERE id=?", peer, ch.ID)
	exec("UPDATE managed_chats SET chat_type='supergroup' WHERE id=?", asset)
	assertVisible(false)
	exec("UPDATE managed_chats SET chat_type='channel' WHERE id=?", asset)
	other, otherCommunity, err := tenantstore.NewRepository(database.NewPlatformDB(s.DB)).CreateTenant(ctx, "wiki-foreign-binding", "Foreign", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	exec("UPDATE managed_chats SET community_id=? WHERE id=?", otherCommunity.ID, asset)
	assertVisible(false)
	exec("UPDATE managed_chats SET community_id=? WHERE id=?", cid, asset)
	assertVisible(true)
	exec("DELETE FROM managed_chats WHERE id=?", asset)
	assertVisible(false)
	replacement := NewID()
	exec("INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id) VALUES(?,?,?,?)", replacement, tid, cid, peer)
	assertVisible(false)
	exec("UPDATE managed_chats SET tenant_id=?,community_id=? WHERE id=?", other.ID, otherCommunity.ID, replacement)
	assertVisible(false)
	exec("DELETE FROM managed_chats WHERE id=?", replacement)
	exec("INSERT INTO channel_backfill_writes(tenant_id,source_table,row_hash,ref_hash,written_asset) VALUES(?,'wiki_channels',UNHEX(SHA2(?,256)),UNHEX(SHA2(?,256)),?)", tid, ch.ID, ch.ID, asset)
	exec("UPDATE wiki_channels SET managed_chat_id=NULL WHERE id=?", ch.ID)
	assertVisible(false) // A recorded prior pin cannot re-enter the unbound branch.
}
