package wikispaces_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	wiki "github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
	"github.com/go-sql-driver/mysql"
)

func isolatedWikiDatabase(t *testing.T, version int) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN not configured")
	}
	cfg, e := mysql.ParseDSN(dsn)
	if e != nil {
		t.Fatal(e)
	}
	cfg.DBName = ""
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	admin, e := sql.Open("mysql", cfg.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "sakura_wspaces_" + database.NewUUIDv7Hex()
	if _, e = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	})
	cfg.DBName = name
	db, e := sql.Open("mysql", cfg.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	migrations := tenantstore.P0Migrations()
	var old, latest []database.Migration
	for _, m := range migrations {
		if m.Version < version {
			old = append(old, m)
		}
		if m.Version <= version {
			latest = append(latest, m)
		}
	}
	apply := func(ms []database.Migration) []int {
		t.Helper()
		r, e := database.NewMigrationRunner(ms...)
		must(e)
		r.LockName = name
		v, e := r.Apply(ctx, db)
		must(e)
		return v.Applied
	}
	apply(old)
	if v := apply(latest); len(v) != 1 || v[0] != version {
		t.Fatal("migration upgrade", version, v)
	}
	if v := apply(latest); len(v) != 0 {
		t.Fatal("migration replay", version, v)
	}
	// Run the current store after checking the specific migration's upgrade.
	apply(migrations)
	return db
}

func TestMySQLWikiSpaces(t *testing.T) {
	db := isolatedWikiDatabase(t, 34)
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	s := wiki.New(pdb, database.DialectMySQL, billing.NewService(pdb, database.DialectMySQL))
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
	a, comm, e := repo.CreateTenant(ctx, "wiki-a", "A", "en-US", "UTC")
	must(e)
	b, other, e := repo.CreateTenant(ctx, "wiki-b", "B", "en-US", "UTC")
	must(e)
	execute := func(query string, args ...any) { t.Helper(); _, e := db.Exec(query, args...); must(e) }
	user := func(tid, cid, role string) (context.Context, string) {
		uid := database.NewUUIDv7Hex()
		execute(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone) VALUES(?,?,'fixture','active','en-US','UTC')`, uid, uid)
		execute(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, tid, uid, role)
		return tenant.WithContext(ctx, tenant.Context{TenantID: tid, CommunityID: cid, ActorID: uid}), uid
	}
	owner, ownerID := user(a.ID, comm.ID, tenant.RoleTenantOwner)
	otherOwner, _ := user(b.ID, other.ID, tenant.RoleTenantOwner)
	moderator, reviewer := user(a.ID, comm.ID, tenant.RoleCommunityMember)
	reader, readerID := user(a.ID, comm.ID, tenant.RoleAnalyst)
	execute(`INSERT INTO team_community_grants(tenant_id,community_id,user_id,role) VALUES(?,?,?,'moderator')`, a.ID, comm.ID, reviewer)
	var wg sync.WaitGroup
	start := make(chan struct{})
	type result struct {
		v wiki.Space
		e error
	}
	results := make(chan result, 2)
	for _, slug := range []string{"field-guide", "guide"} {
		wg.Add(1)
		go func(slug string) {
			defer wg.Done()
			<-start
			v, e := s.Create(owner, comm.ID, slug, "Guide")
			results <- result{v, e}
		}(slug)
	}
	close(start)
	wg.Wait()
	close(results)
	var sp wiki.Space
	wins, denied := 0, 0
	for r := range results {
		if r.e == nil {
			wins++
			sp = r.v
		} else if errors.Is(r.e, billing.ErrEntitlementExceeded) {
			denied++
		} else {
			t.Fatal("concurrent admission", r.e)
		}
	}
	if wins != 1 || denied != 1 || sp.Enabled {
		t.Fatal("quota or opt-in", wins, denied, sp)
	}
	if _, e = s.Create(otherOwner, other.ID, sp.Slug, "Hijack"); !errors.Is(e, wiki.ErrConflict) {
		t.Fatal("slug collision", e)
	}
	if _, e = s.Get(otherOwner, other.ID, sp.ID); !errors.Is(e, wiki.ErrNotFound) {
		t.Fatal("foreign space", e)
	}
	if _, e = s.Get(otherOwner, comm.ID, sp.ID); !errors.Is(e, wiki.ErrForbidden) {
		t.Fatal("foreign membership", e)
	}
	if _, e = s.Get(reader, comm.ID, sp.ID); !errors.Is(e, wiki.ErrForbidden) {
		t.Fatal("ungranted reader", e)
	}
	must(s.SetReader(owner, comm.ID, sp.ID, readerID, true))
	page := func(id int64, asset *tenant.ManagedChat, body string, at int64) {
		t.Helper()
		must(archive.Apply(owner, *asset, at, []knowledgearchive.Mutation{{MessageID: id, PublishedAt: at, ChangedAt: at, Text: body, ProtectionKnown: true}}))
	}
	src, e := repo.BindManagedChat(owner, comm.ID, -10044433311, tenant.ChatTypeChannel, "first", "")
	must(e)
	src2, e := repo.BindManagedChat(owner, comm.ID, -10044433312, tenant.ChatTypeChannel, "second", "")
	must(e)
	foreign, e := repo.BindManagedChat(otherOwner, other.ID, -10044433313, tenant.ChatTypeChannel, "foreign", "")
	must(e)
	if _, e = s.SetSourcePolicy(owner, comm.ID, sp.ID, foreign.ID, 0, true, true); !errors.Is(e, wiki.ErrNotFound) {
		t.Fatal("cross-tenant source policy", e)
	}
	_, e = archive.SetEnabled(owner, *src, true)
	must(e)
	_, e = archive.SetEnabled(owner, *src2, true)
	must(e)
	const mainBot, creator = int64(807), int64(5231)
	execute(`INSERT INTO user_identities(id,user_id,provider,subject) VALUES(?,?,'telegram_oidc','5231')`, database.NewUUIDv7Hex(), ownerID)
	consents := channelindex.New(pdb, database.DialectMySQL)
	probes := 0
	verify := func(_ context.Context, peer, user int64) (channelindex.MainProof, error) {
		probes++
		if peer != src.TelegramChatID || user != creator {
			return channelindex.MainProof{}, channelindex.ErrTelegram
		}
		return channelindex.MainProof{ChatID: peer, MainBotID: mainBot, CreatorTelegramID: user, PublicUsername: "publication_fixture"}, nil
	}
	enrollment, e := consents.Enable(owner, comm.ID, src.ID, 0, mainBot, verify)
	must(e)
	enrollment, e = consents.SetPublic(owner, comm.ID, src.ID, enrollment.Revision, mainBot, true, verify)
	must(e)
	now := time.Now().Unix() + 1
	page(101, src, "private source A verified extract", now)
	page(102, src, "private source B verified extract", now+1)
	page(201, src2, "private C fixture", now)
	must(archive.Apply(owner, *src, now+4, []knowledgearchive.Mutation{{MessageID: 444, PublishedAt: now, Text: "unknown protection"}}))
	_, e = s.SetSourcePolicy(owner, comm.ID, sp.ID, src.ID, 0, true, true)
	must(e)
	_, e = s.SetGrant(owner, comm.ID, sp.ID, src2.ID, 0, true)
	must(e)
	if _, e = s.SetSourcePolicy(moderator, comm.ID, sp.ID, src.ID, 1, false, false); !errors.Is(e, wiki.ErrForbidden) {
		t.Fatal("moderator changed source", e)
	}
	if _, e = s.Sources(reader, comm.ID, sp.ID, src.ID, 10); !errors.Is(e, wiki.ErrForbidden) {
		t.Fatal("private reader obtained source text", e)
	}
	refs, e := s.Sources(owner, comm.ID, sp.ID, src.ID, 10)
	must(e)
	if len(refs) != 2 {
		t.Fatal("unverified source exposed", refs)
	}
	r1, r2 := refs[1], refs[0]
	if r1.MessageID != 101 || r2.MessageID != 102 {
		t.Fatal(refs)
	}
	r1.Excerpt = "verified extract"
	priv, e := s.Sources(owner, comm.ID, sp.ID, src2.ID, 10)
	must(e)
	makeDraft := func(key string, r wiki.Evidence, links []string) wiki.Revision {
		t.Helper()
		in := wiki.DraftInput{Slug: key, Title: key, Markdown: "Published text " + key, Key: "write-" + key, Evidence: []wiki.Evidence{r}, Links: links}
		v, e := s.Draft(owner, comm.ID, sp.ID, in)
		must(e)
		replay, e := s.Draft(owner, comm.ID, sp.ID, in)
		must(e)
		if replay.ID != v.ID {
			t.Fatal("duplicate draft")
		}
		in.Title = "different"
		if _, e = s.Draft(owner, comm.ID, sp.ID, in); !errors.Is(e, wiki.ErrConflict) {
			t.Fatal("idempotency conflict", e)
		}
		if e = s.Review(owner, comm.ID, sp.ID, v.ID, true); !errors.Is(e, wiki.ErrForbidden) {
			t.Fatal("self review", e)
		}
		must(s.Review(moderator, comm.ID, sp.ID, v.ID, true))
		return v
	}
	alpha := makeDraft("alpha", r1, []string{"beta"})
	beta := makeDraft("beta", r2, nil)
	c := makeDraft("private", priv[0], nil)
	_, e = s.Publish(owner, comm.ID, sp.ID, sp.Version, []string{alpha.ID, beta.ID, c.ID})
	must(e)
	sp, e = s.Get(owner, comm.ID, sp.ID)
	must(e)
	view, e := s.Private(reader, comm.ID, sp.ID)
	must(e)
	if len(view.Pages) != 3 {
		t.Fatal("private snapshot")
	}
	if _, e = s.Public(ctx, sp.Slug); !errors.Is(e, wiki.ErrNotFound) {
		t.Fatal("private space open", e)
	}
	sp, e = s.Update(owner, comm.ID, sp.ID, sp.Version, sp.Name, true)
	must(e)
	if _, e = s.Public(ctx, sp.Slug); !errors.Is(e, wiki.ErrNotFound) {
		t.Fatal("enabled exposed previously-private publication", e)
	}
	if _, e = s.Publish(owner, comm.ID, sp.ID, sp.Version, []string{alpha.ID, c.ID}); !errors.Is(e, wiki.ErrEvidence) {
		t.Fatal("private evidence entered public", e)
	}
	pub, e := s.Publish(owner, comm.ID, sp.ID, sp.Version, []string{alpha.ID, beta.ID})
	must(e)
	sp, e = s.Get(owner, comm.ID, sp.ID)
	must(e)
	view, e = s.Public(ctx, sp.Slug)
	must(e)
	wire, _ := json.Marshal(view)
	if len(view.Edges) != 1 || len(view.Pages) != 2 || !strings.Contains(string(wire), "verified extract") || strings.Contains(string(wire), "private source") || strings.Contains(string(wire), src.ID) || strings.Contains(string(wire), "asset_id") || strings.Contains(string(wire), "message_id") {
		t.Fatal("public proof projection", string(wire))
	}
	t.Run("contribution_revoked_after_search", func(t *testing.T) {
		read, err := s.PreparePublicContributionSearch(ctx, consents, mainBot, verify, "alpha", 1)
		if err != nil {
			t.Fatal(err)
		}
		checked := probes
		list, err := read(ctx)
		if err != nil || len(list.Items) != 1 || list.Items[0].Title != "alpha" {
			t.Fatalf("current contribution: %+v %v", list, err)
		}
		_, err = consents.SetPublic(owner, comm.ID, src.ID, enrollment.Revision, mainBot, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		list, err = read(ctx)
		if err != nil || len(list.Items) != 0 || probes != checked {
			t.Fatalf("returned a revoked publication or repeated Telegram verification: %+v %v", list, err)
		}
	})
	if _, e = s.Publish(owner, comm.ID, sp.ID, sp.Version-1, []string{alpha.ID}); !errors.Is(e, wiki.ErrConflict) {
		t.Fatal("stale pointer", e)
	}
	// Two publishers contend on one pointer. Exactly one manifest can commit.
	start = make(chan struct{})
	pubResults := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, e := s.Publish(owner, comm.ID, sp.ID, sp.Version, []string{alpha.ID})
			pubResults <- e
		}()
	}
	close(start)
	wg.Wait()
	close(pubResults)
	wins, denied = 0, 0
	for e := range pubResults {
		if e == nil {
			wins++
		} else if errors.Is(e, wiki.ErrConflict) {
			denied++
		} else {
			t.Fatal(e)
		}
	}
	if wins != 1 || denied != 1 {
		t.Fatal("publication pointer raced", wins, denied)
	}
	sp, e = s.Get(owner, comm.ID, sp.ID)
	must(e)
	restored, e := s.Rollback(owner, comm.ID, sp.ID, pub.ID, sp.Version)
	must(e)
	if restored.ID == pub.ID || restored.Previous != sp.Current {
		t.Fatal("rollback mutated a prior snapshot")
	}
	sp, e = s.Get(owner, comm.ID, sp.ID)
	must(e)
	search, e := s.PublicRead(ctx, sp.Slug, wiki.ReadOptions{Mode: "search", Query: "Published text b"})
	must(e)
	if len(search.Pages) != 1 || search.Pages[0].Slug != "beta" || search.Pages[0].Markdown != "" {
		t.Fatal("search SQL projection", search)
	}
	graph, e := s.PublicRead(ctx, sp.Slug, wiki.ReadOptions{Mode: "graph"})
	must(e)
	if len(graph.Edges) != 1 || len(graph.Pages[0].Evidence) != 0 || graph.Pages[0].Markdown != "" {
		t.Fatal("graph projection", graph)
	}
	article, e := s.PublicRead(ctx, sp.Slug, wiki.ReadOptions{Mode: "page", Slug: "alpha"})
	must(e)
	if len(article.Pages) != 2 || article.Pages[0].Markdown == "" || article.Pages[1].Markdown != "" || len(article.Pages[0].Evidence) != 1 {
		t.Fatal("article projection", article)
	}
	// Telegram replay of an unchanged unprotected source must preserve its proof epoch.
	must(archive.Apply(owner, *src, now+7, []knowledgearchive.Mutation{{MessageID: 102, PublishedAt: now + 1, ChangedAt: now + 5, Text: r2.Text, ProtectionKnown: true}}))
	view, e = s.Public(ctx, sp.Slug)
	must(e)
	if len(view.Pages) != 2 {
		t.Fatal("unchanged source accidentally withdrawn")
	}
	started := time.Now()
	must(archive.BlockTelegramEvidence(owner, *src, 102))
	view, e = s.Public(ctx, sp.Slug)
	must(e)
	if len(view.Pages) != 1 || len(view.Edges) != 0 || len(view.Pages[0].Links) != 0 {
		t.Fatal("source not withdrawn", view)
	}
	t.Logf("Protection revocation through next two-page public snapshot: %s", time.Since(started))
	must(archive.Apply(owner, *src, now+8, []knowledgearchive.Mutation{{MessageID: 102, PublishedAt: now + 1, ChangedAt: now + 6, Text: r2.Text, ProtectionKnown: true}}))
	if e = s.Validate(owner, comm.ID, sp.ID, []wiki.Evidence{r2}); !errors.Is(e, wiki.ErrEvidence) {
		t.Fatal("ABA source proof", e)
	}
	if _, e = s.Rollback(owner, comm.ID, sp.ID, pub.ID, sp.Version); !errors.Is(e, wiki.ErrEvidence) {
		t.Fatal("rollback exposed withdrawn source", e)
	}
	drafts, e := s.Revisions(moderator, comm.ID, sp.ID)
	must(e)
	for _, r := range drafts {
		if r.ID == beta.ID && (r.Status != "unavailable" || r.Title != "" || r.Markdown != "") {
			t.Fatal("private draft leaked", r)
		}
	}
	_, e = archive.SetEnabled(owner, *src, false)
	must(e)
	_, e = archive.SetEnabled(owner, *src, true)
	must(e)
	view, e = s.Public(ctx, sp.Slug)
	must(e)
	if len(view.Pages) != 0 {
		t.Fatal("pause and resume exposed old grants")
	}
	must(s.Withdraw(owner, comm.ID, sp.ID, sp.Version))
	sp, e = s.Get(owner, comm.ID, sp.ID)
	must(e)
	if _, e = s.Public(ctx, sp.Slug); !errors.Is(e, wiki.ErrNotFound) {
		t.Fatal("withdrawn snapshot", e)
	}
	must(s.SetReader(owner, comm.ID, sp.ID, readerID, false))
	if _, e = s.Get(reader, comm.ID, sp.ID); !errors.Is(e, wiki.ErrForbidden) {
		t.Fatal("reader survived revocation", e)
	}
	must(s.Delete(owner, comm.ID, sp.ID, sp.Version))
	_, e = s.Create(owner, comm.ID, "replacement", "Replacement")
	must(e)
	if _, e = s.Create(otherOwner, other.ID, sp.Slug, "Hijack"); !errors.Is(e, wiki.ErrConflict) {
		t.Fatal("retired URL reused", e)
	}
}
