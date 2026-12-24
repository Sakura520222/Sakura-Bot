// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package wiki

import (
	"database/sql"
	"testing"
)

// TestWikiChannelsInvalidationBumpsOnExclusionAndTopicChange 锁定公开频道列表缓存的失效契约：
// 任何会改变公开可见性的写入，都必须在同一事务推进频道 source_generation，否则缓存的版本键不变，
// 接口会继续按旧状态计数。
//
// 断言全部走公开读取路径 PublicReader.Channels：先预热缓存再触发写入，只要漏掉递增，
// page_count 就会停留在旧值。这里覆盖两条曾经缺少递增的写路径：
// 来源被标记为不可用（排除），以及相册流水线改动已发布词条的主题。
func TestWikiChannelsInvalidationBumpsOnExclusionAndTopicChange(t *testing.T) {
	store := isolatedWikiStore(t)
	ctx := t.Context()
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	ch, err := store.RegisterChannel(ctx, ChannelEntity{ID: 940001, Title: "失效契约", Username: "wiki_inv", Broadcast: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultWikiConfig()
	cfg.Enabled = true
	cfg.Public = true
	cfg.HiddenTopics = []string{"隐藏主题"}
	if err := store.ConfigureChannel(ctx, ch.ID, cfg, "test"); err != nil {
		t.Fatal(err)
	}

	// 三个已发布词条：第一个始终公开；flip 将被改成隐藏主题；blank 的主题是空串。
	// 它们各自引用一条独立的消息来源，这里只需要第一个词条的来源。
	_, _, keepSource, _ := seedPublishedWikiPage(t, store, ch.ID, "公开主题", "text", 401)
	flip, _, _, _ := seedPublishedWikiPage(t, store, ch.ID, "其他主题", "text", 402)
	blank, _, _, _ := seedPublishedWikiPage(t, store, ch.ID, "", "text", 403)

	var publishedRevision string
	if err := store.DB.QueryRowContext(ctx, "SELECT published_revision FROM wiki_channels WHERE id=?", ch.ID).Scan(&publishedRevision); err != nil {
		t.Fatal(err)
	}

	reader := NewPublicReader(store)
	generation := func() int64 {
		t.Helper()
		var gen int64
		if err := store.DB.QueryRowContext(ctx, "SELECT source_generation FROM wiki_channels WHERE id=?", ch.ID).Scan(&gen); err != nil {
			t.Fatal(err)
		}
		return gen
	}
	// assertVisible 先让缓存返回最新结果，再核对唯一公开频道的可见词条数。
	assertVisible := func(step string, want int) {
		t.Helper()
		rows, err := reader.Channels(ctx)
		if err != nil {
			t.Fatalf("%s: Channels() failed: %v", step, err)
		}
		if len(rows) != 1 || rows[0]["id"] != ch.ID || rows[0]["page_count"] != want {
			t.Fatalf("%s: want channel %s with page_count=%d, got %#v", step, ch.ID, want, rows)
		}
	}
	changeTopic := func(pageID, title, topic string) bool {
		t.Helper()
		var bumped bool
		err := store.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			bumped, err = updateAlbumPageMetaTx(ctx, tx, ch.ID, pageID, publishedRevision, title, topic)
			return err
		})
		if err != nil {
			t.Fatalf("updateAlbumPageMetaTx(%s) failed: %v", pageID, err)
		}
		return bumped
	}
	excludeUnavailable := func(sourceID string) bool {
		t.Helper()
		var flipped bool
		err := store.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			flipped, err = excludeUnavailableSourceTx(ctx, tx, ch.ID, sourceID)
			return err
		})
		if err != nil {
			t.Fatalf("excludeUnavailableSourceTx(%s) failed: %v", sourceID, err)
		}
		return flipped
	}

	// 预热：空主题不在隐藏列表里，三个词条全部可见。
	assertVisible("warmup", 3)
	gen := generation()

	// 1. 已发布词条的主题改为隐藏主题：必须推进版本标记，缓存随之失效，词条从计数中消失。
	if bumped := changeTopic(flip, "词条B", "隐藏主题"); !bumped {
		t.Fatalf("published page topic change must bump source_generation")
	}
	if got := generation(); got != gen+1 {
		t.Fatalf("topic change: source_generation=%d, want %d", got, gen+1)
	}
	assertVisible("after topic change", 2)
	gen = generation()

	// 2. 主题没有变化（只改标题）：不推进。
	if bumped := changeTopic(flip, "词条B-改名", "隐藏主题"); bumped {
		t.Fatalf("unchanged topic must not bump source_generation")
	}
	if got := generation(); got != gen {
		t.Fatalf("unchanged topic: source_generation=%d, want %d", got, gen)
	}

	// 3. 不在当前发布快照中的词条改主题：不影响公开可见性，不推进。
	draft := NewID()
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_pages (id, channel_id, entity_key, title, slug, kind, topic, updated_at)
		VALUES (?, ?, ?, '草稿', ?, 'Topic', '草稿主题', UTC_TIMESTAMP(6))
	`, draft, ch.ID, Digest(ch.ID, draft), draft); err != nil {
		t.Fatal(err)
	}
	if bumped := changeTopic(draft, "草稿", "隐藏主题"); bumped {
		t.Fatalf("unpublished page topic change must not bump source_generation")
	}
	if got := generation(); got != gen {
		t.Fatalf("unpublished page: source_generation=%d, want %d", got, gen)
	}

	// 4. 主题从空串变为隐藏主题同样算变化：必须推进，最后一个主题可见的词条消失。
	if bumped := changeTopic(blank, "词条E", "隐藏主题"); !bumped {
		t.Fatalf("empty-to-hidden topic change must bump source_generation")
	}
	if got := generation(); got != gen+1 {
		t.Fatalf("empty topic change: source_generation=%d, want %d", got, gen+1)
	}
	assertVisible("after empty topic change", 1)
	gen = generation()

	// 5. 来源被标记为不可用：引用它的词条失去全部有效证据，频道从公开列表中彻底消失。
	if flipped := excludeUnavailable(keepSource); !flipped {
		t.Fatalf("first exclusion must report a flip")
	}
	if got := generation(); got != gen+1 {
		t.Fatalf("exclusion: source_generation=%d, want %d", got, gen+1)
	}
	if rows, err := reader.Channels(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("channel must leave the public list after its last evidence source is excluded: %#v (%v)", rows, err)
	}

	// 6. 来源已处于排除状态时再次标记：没有发生翻转，不推进版本标记。
	if flipped := excludeUnavailable(keepSource); flipped {
		t.Fatalf("re-excluding an already excluded source must not report a flip")
	}
	if got := generation(); got != gen+1 {
		t.Fatalf("repeated exclusion: source_generation=%d, want %d", got, gen+1)
	}
}
