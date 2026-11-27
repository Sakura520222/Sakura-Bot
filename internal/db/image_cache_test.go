package db

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestDetachedImageCacheMySQL(t *testing.T) {
	m := testManager(t)
	ctx := t.Context()
	if err := m.RunVersionedMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	other, _, err := tenantstore.NewRepository(m.PlatformDB()).CreateTenant(ctx, "image-cache-protection", "Image cache fixture", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	owner := tenant.DefaultTenantID
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	description := "cached description"
	ocr := "cached OCR"
	seed := func(c string, text *string, recognized, expired bool) ImageCacheEntry {
		t.Helper()
		digest := strings.Repeat(c, 64)
		entry := ImageCacheEntry{Digest: digest, Path: "data/images/" + digest[:2] + "/" + digest}
		if err := m.UpsertAsset(ctx, ImageAsset{SHA256: digest, MimeType: "image/png", ByteSize: 96,
			StoragePath: entry.Path, Description: text, OCR: text, Recognized: recognized}); err != nil {
			t.Fatal(err)
		}
		if expired {
			if _, err := m.DB.ExecContext(ctx, `UPDATE image_assets SET updated_at=? WHERE sha256=?`, MysqlDatetime6(cutoff.Add(-time.Hour)), digest); err != nil {
				t.Fatal(err)
			}
		}
		return entry
	}
	detached := seed("a", &description, true, true)
	late := seed("b", &ocr, true, true)
	foreignLink := seed("c", &description, true, true)
	seed("d", &description, true, false)
	seed("e", nil, true, true)
	seed("f", nil, false, true)
	foreignAsset := seed("1", &description, true, true)
	if _, err := m.DB.ExecContext(ctx, `UPDATE image_assets SET tenant_id=? WHERE sha256=?`, other.ID, foreignAsset.Digest); err != nil {
		t.Fatal(err)
	}
	link := func(id int64, entry ImageCacheEntry) {
		t.Helper()
		if _, err := m.LinkMessageImage(ctx, MessageImageInput{ChannelID: "100100", MessageID: id,
			ChannelName: "test source", MediaID: "photo:test", SHA256: entry.Digest}); err != nil {
			t.Fatal(err)
		}
	}
	link(1, detached)
	if err := m.MarkMessageImageDeleted(ctx, "100100", 1); err != nil {
		t.Fatal(err)
	}
	link(2, foreignLink)
	if _, err := m.DB.ExecContext(ctx, `UPDATE message_images SET tenant_id=? WHERE channel_id='100100' AND message_id=2`, other.ID); err != nil {
		t.Fatal(err)
	}
	entries, err := m.ListDetachedImageCache(ctx, owner, "", cutoff, 128)
	if err != nil || len(entries) != 2 || entries[0] != detached || entries[1] != late {
		t.Fatalf("unexpected cache candidates: %+v, %v", entries, err)
	}
	link(3, late)
	if done, err := m.EvictDetachedImageCache(ctx, owner, late, cutoff, func() error {
		t.Error("removal called after a live message linked to the image")
		return nil
	}); done || err != nil {
		t.Fatalf("late link was not protected: %v %v", done, err)
	}
	removeFailed := errors.New("fixture unlink error")
	if done, err := m.EvictDetachedImageCache(ctx, owner, detached, cutoff, func() error { return removeFailed }); done || !errors.Is(err, removeFailed) {
		t.Fatalf("unlink error not returned: %v %v", done, err)
	}
	asset, err := m.GetAsset(ctx, detached.Digest)
	if err != nil || asset == nil || asset.StoragePath != detached.Path {
		t.Fatalf("failed unlink lost the original reference: %+v %v", asset, err)
	}
	removals := 0
	done, err := m.EvictDetachedImageCache(ctx, owner, detached, cutoff, func() error { removals++; return nil })
	if err != nil || !done || removals != 1 {
		t.Fatalf("detached cache not evicted: %v %d %v", done, removals, err)
	}
	asset, err = m.GetAsset(ctx, detached.Digest)
	if err != nil || asset == nil || asset.StoragePath != "" || !asset.Recognized ||
		asset.Description == nil || *asset.Description != description || asset.OCR == nil || *asset.OCR != description {
		t.Fatalf("cache eviction affected stored recognition: %+v %v", asset, err)
	}
	historical, err := m.GetMessageImage(ctx, "100100", 1)
	if err != nil || historical == nil || !historical.Deleted {
		t.Fatalf("cache eviction affected historical message: %+v %v", historical, err)
	}
	entries, err = m.ListDetachedImageCache(ctx, owner, "", cutoff, 128)
	if err != nil || len(entries) != 0 {
		t.Fatalf("evicted or active assets re-entered the queue: %+v %v", entries, err)
	}
}
