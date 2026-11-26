package wikispaces_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	wiki "github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

func TestMySQLWikiDomainTickets(t *testing.T) {
	db := isolatedWikiDatabase(t, 36)
	ctx := t.Context()
	pdb := database.NewPlatformDB(db)
	svc := billing.NewService(pdb, database.DialectMySQL)
	s := wiki.New(pdb, database.DialectMySQL, svc)
	repo := tenantstore.NewRepository(pdb)
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	reject := func(e error) {
		t.Helper()
		if !errors.Is(e, wiki.ErrForbidden) && !errors.Is(e, wiki.ErrNotFound) && !errors.Is(e, wiki.ErrConflict) && !errors.Is(e, billing.ErrEntitlementExceeded) {
			t.Fatalf("expected denied operation, got %v", e)
		}
	}
	sql := func(q string, args ...any) { t.Helper(); _, e := db.ExecContext(ctx, q, args...); must(e) }
	type site struct {
		ctx           context.Context
		uid, tid, cid string
		space         wiki.Space
	}
	makeSite := func(slug string) site {
		t.Helper()
		tn, c, e := repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		must(e)
		uid := database.NewUUIDv7Hex()
		sql(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone) VALUES(?,?,'owner','active','en-US','UTC')`, uid, uid)
		sql(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')`, tn.ID, uid)
		a := tenant.WithContext(ctx, tenant.Context{TenantID: tn.ID, CommunityID: c.ID, ActorID: uid})
		sp, e := s.Create(a, c.ID, slug, "Guide")
		must(e)
		sp, e = s.Update(a, c.ID, sp.ID, sp.Version, sp.Name, true)
		must(e)
		return site{a, uid, tn.ID, c.ID, sp}
	}
	a, b := makeSite("domain-a"), makeSite("domain-b")
	const host = "guide.example.com"
	const central = "console.example.org"
	if e := s.RequestDomain(a.ctx, a.cid, a.space.ID, host, central); !errors.Is(e, billing.ErrEntitlementExceeded) {
		t.Fatal("free entitlement", e)
	}
	for _, v := range []site{a, b} {
		_, e := svc.UpsertSubscription(v.ctx, "pro", time.Now(), nil)
		must(e)
	}
	if e := s.RequestDomain(a.ctx, a.cid, a.space.ID, central, central); !errors.Is(e, wiki.ErrInput) {
		t.Fatal("central host claimed", e)
	}
	if e := s.RequestDomain(a.ctx, a.cid, a.space.ID, "127.0.0.1", central); !errors.Is(e, wiki.ErrInput) {
		t.Fatal("non-domain accepted", e)
	}
	must(s.RequestDomain(a.ctx, a.cid, a.space.ID, host, central))
	initial, e := s.DomainSettings(a.ctx, a.cid, a.space.ID)
	must(e)
	if initial.Bound != nil || initial.Record != "_sakura-wiki."+host || !strings.HasPrefix(initial.Value, "sakura-wiki=") {
		t.Fatal("missing TXT challenge")
	}
	if _, e = s.DomainByHost(ctx, host); !errors.Is(e, wiki.ErrNotFound) {
		t.Fatal("unverified host visible", e)
	}
	lookup := func(values ...string) func(context.Context, string) ([]string, error) {
		return func(_ context.Context, record string) ([]string, error) {
			if record != "_sakura-wiki."+host+"." {
				t.Error("incorrect DNS lookup", record)
			}
			return values, nil
		}
	}
	if e = s.VerifyDomain(a.ctx, a.cid, a.space.ID, lookup("wrong")); !errors.Is(e, wiki.ErrEvidence) {
		t.Fatal("invalid TXT accepted", e)
	}
	sql("UPDATE wiki_space_domain_requests SET expires_at=UNIX_TIMESTAMP()-1 WHERE tenant_id=? AND space_id=?", a.tid, a.space.ID)
	reject(s.VerifyDomain(a.ctx, a.cid, a.space.ID, lookup(initial.Value)))
	for _, v := range []site{a, b} {
		must(s.RequestDomain(v.ctx, v.cid, v.space.ID, host, central))
	}
	d1, e := s.DomainSettings(a.ctx, a.cid, a.space.ID)
	must(e)
	d2, e := s.DomainSettings(b.ctx, b.cid, b.space.ID)
	must(e)
	if initial.Value == d1.Value || d1.Value == d2.Value {
		t.Fatal("proof reused")
	}
	if e = s.VerifyDomain(a.ctx, a.cid, a.space.ID, lookup(initial.Value)); !errors.Is(e, wiki.ErrEvidence) {
		t.Fatal("stale TXT accepted", e)
	}
	// Two independent tenant owners can both publish a TXT challenge. The hostname
	// must acquire exactly one verified binding even when both DNS proofs are present.
	type outcome struct {
		v site
		e error
	}
	race := make(chan outcome, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, v := range []site{a, b} {
		wg.Add(1)
		go func(v site) {
			defer wg.Done()
			<-start
			e := s.VerifyDomain(v.ctx, v.cid, v.space.ID, lookup(d1.Value, d2.Value))
			race <- outcome{v, e}
		}(v)
	}
	close(start)
	wg.Wait()
	close(race)
	wins := 0
	var winner, loser site
	for rr := range race {
		if rr.e == nil {
			wins++
			winner = rr.v
		} else {
			if !errors.Is(rr.e, wiki.ErrConflict) {
				t.Fatal("host conflict", rr.e)
			}
			loser = rr.v
		}
	}
	if wins != 1 {
		t.Fatal("host claim race", wins)
	}
	domain, e := s.DomainByHost(ctx, "GUIDE.EXAMPLE.COM.")
	must(e)
	if domain.SpaceID != winner.space.ID {
		t.Fatal("wrong domain owner")
	}
	const second = "second.example.com"
	must(s.RequestDomain(loser.ctx, loser.cid, loser.space.ID, second, central))
	own, e := s.DomainSettings(loser.ctx, loser.cid, loser.space.ID)
	must(e)
	must(s.VerifyDomain(loser.ctx, loser.cid, loser.space.ID, func(_ context.Context, name string) ([]string, error) {
		if name != "_sakura-wiki."+second+"." {
			t.Error(name)
		}
		return []string{own.Value}, nil
	}))
	other, e := s.DomainByHost(ctx, second)
	must(e)
	parent := database.NewUUIDv7Hex()
	sql(`INSERT INTO auth_sessions(id,user_id,tenant_id,access_hash,refresh_hash,csrf_token,access_until,refresh_until)
 VALUES(?,?,?,?,?,?,UTC_TIMESTAMP(6)+INTERVAL 1 HOUR,UTC_TIMESTAMP(6)+INTERVAL 2 HOUR)`, parent, winner.uid, winner.tid, parent+"1", parent+"2", parent)
	verifier := strings.Repeat("0a", 32)
	digest := func(token string) []byte {
		b, e := hex.DecodeString(token)
		must(e)
		x := sha256.Sum256(b)
		return x[:]
	}
	challenge := hex.EncodeToString(digest(verifier))
	issue := func() string {
		t.Helper()
		ticket, e := s.IssueDomainTicket(winner.ctx, domain, parent, challenge)
		must(e)
		return ticket
	}
	ticket := issue()
	if _, e = s.ExchangeDomainTicket(ctx, other, ticket, verifier); e == nil {
		t.Fatal("ticket crossed host")
	}
	if _, e = s.ExchangeDomainTicket(ctx, domain, ticket, strings.Repeat("bb", 32)); e == nil {
		t.Fatal("ticket crossed browser")
	}
	sql("UPDATE wiki_domain_tickets SET expires_at=UNIX_TIMESTAMP()-1 WHERE tenant_id=? AND token_hash=?", winner.tid, digest(ticket))
	_, e = s.ExchangeDomainTicket(ctx, domain, ticket, verifier)
	reject(e)
	// Reusing a previously valid route struct cannot substitute for the currently
	// verified hostname at the instant the authorization code is consumed.
	forged := domain
	forged.Host = other.Host
	ticket = issue()
	_, e = s.ExchangeDomainTicket(ctx, forged, ticket, verifier)
	reject(e)
	type exchange struct {
		token string
		e     error
	}
	answers := make(chan exchange, 2)
	start = make(chan struct{})
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tok, e := s.ExchangeDomainTicket(ctx, domain, ticket, verifier)
			answers <- exchange{tok, e}
		}()
	}
	close(start)
	wg.Wait()
	close(answers)
	wins = 0
	reader := ""
	for ans := range answers {
		if ans.e == nil {
			wins++
			reader = ans.token
		} else {
			reject(ans.e)
		}
	}
	if wins != 1 || reader == "" {
		t.Fatal("one-time exchange race", wins)
	}
	actor, e := s.DomainReader(ctx, domain, reader)
	must(e)
	if actor.ActorID != winner.uid || actor.TenantID != winner.tid || actor.CommunityID != winner.cid {
		t.Fatal("incorrect local session", actor)
	}
	_, e = s.DomainReader(ctx, other, reader)
	reject(e)
	_, e = svc.UpsertSubscription(winner.ctx, "free", time.Now(), nil)
	must(e)
	_, e = s.DomainByHost(ctx, host)
	reject(e)
	_, e = s.DomainReader(ctx, domain, reader)
	reject(e)
	_, e = svc.UpsertSubscription(winner.ctx, "pro", time.Now(), nil)
	must(e)
	pending := issue()
	sql("UPDATE auth_sessions SET revoked_at=UTC_TIMESTAMP(6) WHERE id=?", parent)
	_, e = s.DomainReader(ctx, domain, reader)
	reject(e)
	_, e = s.ExchangeDomainTicket(ctx, domain, pending, verifier)
	reject(e)
	_, e = s.IssueDomainTicket(ctx, domain, parent, challenge)
	reject(e)
	sql("UPDATE auth_sessions SET revoked_at=NULL WHERE id=?", parent)
	sql("UPDATE tenant_members SET status='inactive' WHERE tenant_id=? AND user_id=?", winner.tid, winner.uid)
	_, e = s.DomainReader(ctx, domain, reader)
	reject(e)
	_, e = s.IssueDomainTicket(ctx, domain, parent, challenge)
	reject(e)
	_, e = s.ExchangeDomainTicket(ctx, domain, pending, verifier)
	reject(e)
	sql("UPDATE tenant_members SET status='active' WHERE tenant_id=? AND user_id=?", winner.tid, winner.uid)
	sql("UPDATE wiki_space_domains SET verified_at=UNIX_TIMESTAMP()-2592001 WHERE tenant_id=? AND id=?", winner.tid, domain.ID)
	_, e = s.DomainByHost(ctx, host)
	reject(e)
	sql("UPDATE wiki_space_domains SET verified_at=UNIX_TIMESTAMP() WHERE tenant_id=? AND id=?", winner.tid, domain.ID)
	pending = issue()
	sp, e := s.Get(winner.ctx, winner.cid, winner.space.ID)
	must(e)
	sp, e = s.Update(winner.ctx, winner.cid, sp.ID, sp.Version, sp.Name, false)
	must(e)
	_, e = s.DomainByHost(ctx, host)
	reject(e)
	_, e = s.ExchangeDomainTicket(ctx, domain, pending, verifier)
	reject(e)
	_, e = s.DomainReader(ctx, domain, reader)
	reject(e)
	_, e = s.IssueDomainTicket(ctx, domain, parent, challenge)
	reject(e)
	must(s.Delete(winner.ctx, winner.cid, sp.ID, sp.Version))
	var left int
	must(db.QueryRow("SELECT COUNT(*) FROM wiki_space_domains WHERE tenant_id=? AND space_id=?", winner.tid, sp.ID).Scan(&left))
	if left != 0 {
		t.Fatal("deleted space retained domain binding")
	}
}
