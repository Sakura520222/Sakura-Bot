package knowledgearchive

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

//go:embed testdata/shared_sqlite.sql
var sharedFixture string

func TestSharedKnowledgeStores(t *testing.T) {
	for _, backend := range []string{"sqlite", "qdrant"} {
		t.Run(backend, func(t *testing.T) {
			var vectors vectorstore.Store
			if backend == "qdrant" {
				endpoint := os.Getenv("QDRANT_TEST_URL")
				if endpoint == "" {
					t.Skip("QDRANT_TEST_URL is not configured")
				}
				v, err := vectorstore.NewQdrant(endpoint, os.Getenv("QDRANT_TEST_API_KEY"))
				if err != nil {
					t.Fatal(err)
				}
				vectors = v
			} else {
				local := vectorstore.NewLocal(t.TempDir())
				defer local.Close()
				vectors = local
			}
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "sharing.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err = db.Exec("PRAGMA foreign_keys=ON;" + fixtureDDL + sharedFixture + "CREATE TABLE tenants(id TEXT PRIMARY KEY,status TEXT);"); err != nil {
				t.Fatal(err)
			}
			var chats []tenant.ManagedChat
			for i := range 2 {
				c := tenant.ManagedChat{ID: database.NewUUIDv7Hex(), TenantID: database.NewUUIDv7Hex(), CommunityID: database.NewUUIDv7Hex(), Enabled: true, ChatType: tenant.ChatTypeChannel, TelegramChatID: -1001111111100 - int64(i)}
				if _, err = db.Exec(`INSERT INTO tenants(id,status) VALUES(?,'active')`, c.TenantID); err != nil {
					t.Fatal(err)
				}
				if _, err = db.Exec(`INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id,enabled,chat_type) VALUES(?,?,?,?,TRUE,'channel')`, c.ID, c.TenantID, c.CommunityID, c.TelegramChatID); err != nil {
					t.Fatal(err)
				}
				chats = append(chats, c)
			}
			exerciseShared(t, db, database.DialectSQLite, vectors, chats)
		})
	}
}

func TestSharedWorkerClearsDeletedSourceWhileEmbeddingRetries(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "blocked-shared.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec("PRAGMA foreign_keys=ON;" + fixtureDDL + sharedFixture + "CREATE TABLE tenants(id TEXT PRIMARY KEY,status TEXT);")
	must(err)
	c := tenant.ManagedChat{
		ID: database.NewUUIDv7Hex(), TenantID: database.NewUUIDv7Hex(), CommunityID: database.NewUUIDv7Hex(),
		Enabled: true, ChatType: tenant.ChatTypeChannel, TelegramChatID: -1001111111130,
	}
	_, err = db.Exec(`INSERT INTO tenants(id,status) VALUES(?,'active')`, c.TenantID)
	must(err)
	_, err = db.Exec(`INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id,enabled,chat_type) VALUES(?,?,?,?,TRUE,'channel')`, c.ID, c.TenantID, c.CommunityID, c.TelegramChatID)
	must(err)
	pdb := database.NewPlatformDB(db)
	archive := NewStore(pdb.Scoped(), database.DialectSQLite)
	now := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
	archive.now = func() time.Time { return now }
	owner := tenant.WithContext(ctx, tenant.Context{TenantID: c.TenantID})
	_, err = archive.SetEnabled(owner, c, true)
	must(err)
	vectors := vectorstore.NewLocal(t.TempDir())
	defer vectors.Close()
	model := vectorstore.Model{ID: "fixture", Dimension: 2}
	providerDown := errors.New("fixture embedding provider unavailable")
	blocked := true
	s := NewSharing(archive, pdb, vectors, model, 1, func(_ context.Context, text string) ([]float32, error) {
		if blocked && text == "Waiting to be embedded" {
			return nil, providerDown
		}
		return []float32{1, 0}, nil
	}, DefaultShareLimits())
	must(archive.Apply(owner, c, 1, []Mutation{{ProtectionKnown: true, MessageID: 1, PublishedAt: now.Unix() + 1, Text: "Will be deleted"},
		{ProtectionKnown: true, MessageID: 2, PublishedAt: now.Unix() + 1, Text: "Still live"}}))
	must(s.Consent(owner, c, true, "Shared archive", ""))
	state, err := s.OwnerState(owner, c)
	must(err)
	grant := state.ID
	must(s.Review(ctx, grant, "reviewer", true))
	for range 2 {
		if worked, err := s.ProcessOne(ctx); !worked || err != nil {
			t.Fatalf("failed to index the original sources: %v %v", worked, err)
		}
	}
	must(archive.Apply(owner, c, 2, []Mutation{{ProtectionKnown: true, MessageID: 3, PublishedAt: now.Unix() + 2, Text: "Waiting to be embedded"}}))
	must(archive.Apply(owner, c, 3, []Mutation{{MessageID: 1, Deleted: true}}))
	if worked, err := s.ProcessOne(ctx); !worked || !errors.Is(err, providerDown) {
		t.Fatalf("embedding failure was not preserved: %v %v", worked, err)
	}
	var cursor Cursor
	must(db.QueryRow(`SELECT cursor_revision,cursor_message_id FROM shared_knowledge_indexes WHERE tenant_id=? AND id=?`, c.TenantID, grant).
		Scan(&cursor.Revision, &cursor.MessageID))
	if cursor != (Cursor{Revision: 1, MessageID: 2}) {
		t.Fatalf("cleanup changed the indexing cursor: %+v", cursor)
	}
	scope, err := vectorstore.NewSharedScope(owner, &c, model, grant)
	must(err)
	hits, err := vectors.Search(owner, scope, []float32{1, 0}, 4)
	must(err)
	state, err = s.OwnerState(owner, c)
	must(err)
	if state.Indexed != 1 || len(hits) != 1 || hits[0].ID != "2" {
		t.Fatalf("deleted data remains or the live source was removed: %v %v", state.Indexed, hits)
	}
	blocked = false
	now = now.Add(time.Minute)
	for range 2 {
		if worked, err := s.ProcessOne(ctx); !worked || err != nil {
			t.Fatalf("failed to resume the original cursor: %v %v", worked, err)
		}
	}
	state, err = s.OwnerState(owner, c)
	must(err)
	if state.Indexed != 2 {
		t.Fatalf("ordinary indexing did not resume cleanly: %+v", state)
	}
}

func TestSharedTelegramProtectionRevocationAndRecovery(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "shared-protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec("PRAGMA foreign_keys=ON;" + fixtureDDL + sharedFixture + "CREATE TABLE tenants(id TEXT PRIMARY KEY,status TEXT);")
	must(err)
	chat := tenant.ManagedChat{ID: database.NewUUIDv7Hex(), TenantID: database.NewUUIDv7Hex(), CommunityID: database.NewUUIDv7Hex(),
		Enabled: true, ChatType: tenant.ChatTypeChannel, TelegramChatID: -1001111111141}
	_, err = db.Exec(`INSERT INTO tenants(id,status) VALUES(?,'active')`, chat.TenantID)
	must(err)
	_, err = db.Exec(`INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id,enabled,chat_type) VALUES(?,?,?,?,TRUE,'channel')`,
		chat.ID, chat.TenantID, chat.CommunityID, chat.TelegramChatID)
	must(err)
	owner := tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID})
	reader := tenant.WithContext(ctx, tenant.Context{TenantID: database.NewUUIDv7Hex()})
	platform := database.NewPlatformDB(db)
	archive := NewStore(platform.Scoped(), database.DialectSQLite)
	now := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
	archive.now = func() time.Time { return now }
	_, err = archive.SetEnabled(owner, chat, true)
	must(err)
	post := Mutation{ProtectionKnown: true, MessageID: 1, PublishedAt: now.Unix() + 1, ChangedAt: now.Unix() + 1, Text: "Ordinary shared post"}
	must(archive.Apply(owner, chat, 1, []Mutation{
		post,
		{ProtectionKnown: true, Protected: true, MessageID: 2, PublishedAt: post.PublishedAt, Text: "Protected archive fixture"},
		{MessageID: 3, PublishedAt: post.PublishedAt, Text: "Unverified archive fixture"},
	}))
	vectors := vectorstore.NewLocal(t.TempDir())
	defer vectors.Close()
	model := vectorstore.Model{ID: "protection-fixture", Dimension: 2}
	const revokedDuringEmbedding = "Protection enabled during embedding"
	var indexed []string
	sharing := NewSharing(archive, platform, vectors, model, 1, func(_ context.Context, text string) ([]float32, error) {
		if text != "query" {
			indexed = append(indexed, text)
		}
		if text == revokedDuringEmbedding {
			return []float32{1, 0}, archive.BlockTelegramEvidence(owner, chat, 4)
		}
		return []float32{1, 0}, nil
	}, DefaultShareLimits())
	must(sharing.Consent(owner, chat, true, "Shared archive", ""))
	state, err := sharing.OwnerState(owner, chat)
	must(err)
	grant := state.ID
	must(sharing.Review(ctx, grant, "reviewer", true))
	step := func() {
		t.Helper()
		if worked, err := sharing.ProcessOne(ctx); !worked || err != nil {
			t.Fatalf("shared index step: %v %v", worked, err)
		}
	}
	step()
	step()
	if len(indexed) != 1 || indexed[0] != post.Text {
		t.Fatalf("embedding received protected or unverified content: %v", indexed)
	}
	before, err := sharing.Search(reader, []string{grant}, "query", 4)
	if err != nil || len(before) != 1 || before[0].MessageID != post.MessageID {
		t.Fatalf("ordinary archive evidence missing: %v %v", before, err)
	}
	if _, err := sharing.Citation(reader, grant, post.MessageID, before[0].Revision); err != nil {
		t.Fatal(err)
	}
	scope, err := vectorstore.NewSharedScope(owner, &chat, model, grant)
	must(err)

	post.Protected = true
	post.ChangedAt++
	must(archive.ApplyBotPost(owner, chat, 10, post))
	private, err := archive.List(owner, chat, Cursor{}, 10)
	if err != nil || len(private.Items) != 3 || private.Items[0].Revision != before[0].Revision || private.Items[0].Text != post.Text {
		t.Fatalf("protection change altered the private revision or content: %+v %v", private, err)
	}
	if hits, err := vectors.Search(owner, scope, []float32{1, 0}, 4); err != nil || len(hits) != 1 {
		t.Fatalf("expected the old point before asynchronous cleanup: %v %v", hits, err)
	}
	if err := sharing.Verify(reader, before); !errors.Is(err, ErrSharedDenied) {
		t.Fatalf("previous evidence remained valid after protection: %v", err)
	}
	if _, err := sharing.Citation(reader, grant, post.MessageID, before[0].Revision); !errors.Is(err, ErrSharedDenied) {
		t.Fatalf("citation remained available after protection: %v", err)
	}
	if hits, err := sharing.Search(reader, []string{grant}, "query", 4); !errors.Is(err, ErrNoSources) || len(hits) != 0 {
		t.Fatalf("stale protected point escaped the archive check: %v %v", hits, err)
	}
	now = now.Add(time.Minute)
	step()
	if hits, err := vectors.Search(owner, scope, []float32{1, 0}, 4); err != nil || len(hits) != 0 || len(indexed) != 1 {
		t.Fatalf("index did not remove the stale point without embedding it again: %v %v", hits, err)
	}

	post.Protected = false
	post.ChangedAt++
	must(archive.ApplyBotPost(owner, chat, 11, post))
	post.ChangedAt++
	must(archive.ApplyBotPost(owner, chat, 12, post))
	restored, err := archive.State(owner, chat)
	if err != nil || restored.Revision != before[0].Revision+1 {
		t.Fatalf("renewed proof must advance the cursor exactly once: %+v %v", restored, err)
	}
	now = now.Add(time.Minute)
	step()
	step()
	after, err := sharing.Search(reader, []string{grant}, "query", 4)
	if err != nil || len(after) != 1 || after[0].Revision != restored.Revision || after[0].Text != post.Text || len(indexed) != 2 || indexed[1] != post.Text {
		t.Fatalf("source did not rejoin the index after the proof was restored: %v %v", after, err)
	}

	must(archive.ApplyBotPost(owner, chat, 13, Mutation{ProtectionKnown: true, MessageID: 4,
		PublishedAt: now.Unix() + 1, ChangedAt: now.Unix() + 1, Text: revokedDuringEmbedding}))
	now = now.Add(time.Minute)
	step()
	if hits, err := vectors.Search(owner, scope, []float32{1, 0}, 4); err != nil || len(hits) != 1 || hits[0].ID != "1" || len(indexed) != 3 {
		t.Fatalf("an embedding completed after revocation was published: %v %v", hits, err)
	}
}

func exerciseShared(t *testing.T, db *sql.DB, dialect database.Dialect, vectors vectorstore.Store, chats []tenant.ManagedChat) {
	t.Helper()
	pdb := database.NewPlatformDB(db)
	archive := NewStore(pdb.Scoped(), dialect)
	now := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
	archive.now = func() time.Time { return now }
	var embeds atomic.Int32
	started, unblock := make(chan struct{}), make(chan struct{})
	model := vectorstore.Model{ID: "shared-integration-v1", Dimension: 2}
	s := NewSharing(archive, pdb, vectors, model, 1, func(ctx context.Context, text string) ([]float32, error) {
		if strings.Contains(text, "EDGE_PRIVATE_FIXTURE") {
			t.Error("device-attested text reached shared embedding")
		}
		if strings.Contains(text, "example.org") {
			t.Error("untrusted URL reached embedding provider")
		}
		embeds.Add(1)
		if strings.Contains(text, "hold-current-embedding") {
			close(started)
			select {
			case <-unblock:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []float32{1, 0}, nil
	}, ShareLimits{DailyPosts: 2, DailyBytes: 160, MaxItems: 1, MaxBytes: 1024, DailyQuestions: 3})
	requester := tenant.WithContext(t.Context(), tenant.Context{TenantID: database.NewUUIDv7Hex(), ActorID: "requester"})
	owners := make([]context.Context, len(chats))
	ids := make([]string, len(chats))
	for i, c := range chats {
		owners[i] = tenant.WithContext(t.Context(), tenant.Context{TenantID: c.TenantID, ActorID: "owner"})
		if _, err := archive.SetEnabled(owners[i], c, true); err != nil {
			t.Fatal(err)
		}
		if err := pdb.Scoped().WithTenantTx(owners[i], nil, func(tx *database.TenantTx) error {
			_, err := archive.ImportEdgeHistory(owners[i], tx, c, now.Unix()-10, []Mutation{{MessageID: 900, PublishedAt: now.Unix(), ChangedAt: now.Unix(), Text: "EDGE_PRIVATE_FIXTURE"}}, database.NewUUIDv7Hex())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := archive.Apply(owners[i], c, 1, []Mutation{{ProtectionKnown: true, MessageID: 1, PublishedAt: now.Unix() + 2, Text: "Research https://example.org/private and text"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Consent(owners[i], c, true, "Shared research", ""); err != nil {
			t.Fatal(err)
		}
		state, err := s.OwnerState(owners[i], c)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = state.ID
	}
	if pub, err := s.Catalog(requester, ""); err != nil || len(pub) != 0 {
		t.Fatal(pub, err)
	}
	if _, err := s.Search(requester, ids, "question", 4); !errors.Is(err, ErrSharedDenied) || embeds.Load() != 0 {
		t.Fatal(err)
	}
	if err := s.Consent(owners[1], chats[0], false, "", ids[0]); !errors.Is(err, tenant.ErrCrossTenantAccess) {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := s.Review(t.Context(), id, "reviewer", true); err != nil {
			t.Fatal(err)
		}
	}
	for range 6 {
		if _, err := s.ProcessOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := s.Search(requester, ids, "question", 4)
	if err != nil || len(hits) != 2 || embeds.Load() != 3 {
		t.Fatalf("hits=%v embeds=%d err=%v", hits, embeds.Load(), err)
	}
	for _, h := range hits {
		if strings.Contains(h.Text, "example.org") || !strings.Contains(h.Text, "[link omitted]") {
			t.Fatal(h)
		}
	}
	if err := s.Verify(requester, hits); err != nil {
		t.Fatal(err)
	}
	// Even an identically named private archive partition cannot contaminate shared results.
	priv, err := vectorstore.NewArchiveScope(owners[0], &chats[0], model, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := vectors.Upsert(owners[0], priv, []vectorstore.Point{{ID: "2", Text: "999", Vector: []float32{1, 0}}}); err != nil {
		t.Fatal(err)
	}
	defer vectors.ClearArchive(owners[0], priv)
	for range 2 {
		got, err := s.Search(requester, []string{ids[0]}, "query", 4)
		if err != nil || len(got) != 1 || got[0].ShareID != ids[0] {
			t.Fatal(got, err)
		}
	}
	if _, err := s.Search(requester, ids, "query", 4); !errors.Is(err, ErrSharedQuota) {
		t.Fatalf("requester daily quota: %v", err)
	}
	if err := archive.Apply(owners[0], chats[0], 2, []Mutation{{ProtectionKnown: true, MessageID: 2, PublishedAt: now.Unix() + 3, Text: "over storage limit"}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	for range 5 {
		if _, err := s.ProcessOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	st, err := s.OwnerState(owners[0], chats[0])
	if err != nil || st.Skipped != 1 || st.Indexed != 1 || st.Today != 1 {
		t.Fatal(st, err)
	}
	overBytes := s.archive.db.WithTenantTx(owners[0], nil, func(tx *database.TenantTx) error {
		return s.reserveDaily(owners[0], tx, chats[0].ID, s.limits.DailyBytes, s.limits.DailyBytes, s.limits.DailyPosts)
	})
	if !errors.Is(overBytes, ErrSharedQuota) {
		t.Fatalf("byte quota %v", overBytes)
	}
	if err := archive.Apply(owners[0], chats[0], 3, []Mutation{{ProtectionKnown: true, MessageID: 1, PublishedAt: now.Unix() + 4, Text: "hold-current-embedding"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(requester, hits); !errors.Is(err, ErrSharedDenied) {
		t.Fatalf("old revision remained visible: %v", err)
	}
	now = now.Add(time.Minute)
	work := make(chan error, 1)
	go func() {
		for range 4 {
			_, err := s.ProcessOne(context.Background())
			if err != nil {
				work <- err
				return
			}
		}
		work <- nil
	}()
	select {
	case <-started:
	case err := <-work:
		t.Fatalf("worker never reached provider: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("provider timeout")
	}
	begin := time.Now()
	if err := s.Consent(owners[0], chats[0], false, "", ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Citation(requester, ids[0], 1, 1); !errors.Is(err, ErrSharedDenied) {
		t.Fatal(err)
	}
	t.Logf("Revocation and a denied fresh citation while embedding blocked: %v", time.Since(begin))
	close(unblock)
	if err := <-work; err != nil {
		t.Fatal(err)
	}
	overPosts := s.archive.db.WithTenantTx(owners[0], nil, func(tx *database.TenantTx) error {
		return s.reserveDaily(owners[0], tx, chats[0].ID, 1, s.limits.DailyBytes, s.limits.DailyPosts)
	})
	if !errors.Is(overPosts, ErrSharedQuota) {
		t.Fatalf("post count quota %v", overPosts)
	}
	// The stale worker's completed write is invisible and eventually erased. Private points remain.
	now = now.Add(time.Minute)
	for range 6 {
		if _, err := s.ProcessOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	scope, _ := vectorstore.NewSharedScope(owners[0], &chats[0], model, ids[0])
	if got, err := vectors.Search(owners[0], scope, []float32{1, 0}, 5); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := vectors.Search(owners[0], priv, []float32{1, 0}, 5); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	nextModel := model
	nextModel.ID += "-new"
	rotated := NewSharing(archive, pdb, vectors, nextModel, 2, s.embed, s.limits)
	now = now.Add(24 * time.Hour)
	for range 5 {
		if _, err := rotated.ProcessOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if old, err := s.Catalog(requester, ""); err != nil || len(old) != 0 {
		t.Fatal("old model still authorized", old, err)
	}
	if result, err := rotated.Search(requester, []string{ids[1]}, "new model", 2); err != nil || len(result) != 1 {
		t.Fatal(result, err)
	}
	now = now.Add(time.Minute)
	if _, err := s.ProcessOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if pub, err := rotated.Catalog(requester, ""); err != nil || len(pub) != 1 {
		t.Fatal("older replica rolled back the model", pub, err)
	}
	if err := s.Review(t.Context(), ids[1], "reviewer", false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Catalog(requester, ""); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	now = now.Add(time.Minute)
	for range 3 {
		if _, err := s.ProcessOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(24 * time.Hour)
	if err := s.archive.db.WithTenantTx(owners[0], nil, func(tx *database.TenantTx) error {
		return s.reserveDaily(owners[0], tx, chats[0].ID, 1, s.limits.DailyBytes, s.limits.DailyPosts)
	}); err != nil {
		t.Fatalf("new UTC day: %v", err)
	}
	outcomes := make(chan error, 8)
	for range cap(outcomes) {
		go func() {
			outcomes <- s.archive.db.WithTenantTx(owners[0], nil, func(tx *database.TenantTx) error { return s.reserveDaily(owners[0], tx, "concurrent_test", 1, 100, 3) })
		}()
	}
	admitted := 0
	for range cap(outcomes) {
		err := <-outcomes
		if err == nil {
			admitted++
		} else if !errors.Is(err, ErrSharedQuota) {
			t.Fatal(err)
		}
	}
	if admitted != 3 {
		t.Fatalf("concurrent admissions: %d", admitted)
	}
}
