// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

const crashFixtureInitial = "synthetic-before-reconnect"
const crashFixtureUpdated = "synthetic-after-reconnect"
const crashFixtureCheckpoint = "verified_checkpoint_committed"
const crashFixtureResumed = "checkpoint_and_peer_resumed"

var crashFixturePeer = Peer{ID: 7234567890, Hash: 84214057}

func crashFixtureStore(t *testing.T, db *sql.DB, env string) *Store {
	t.Helper()
	cfg := config.New(env, filepath.Join(filepath.Dir(env), "config.json"))
	store, err := Open(cfg, database.NewPlatformDB(db), database.DialectMySQL)
	if err != nil || store == nil {
		t.Fatalf("open fixture worker: %v", err)
	}
	return store
}

func TestMySQLHostedUserBotWorkerCrash(t *testing.T) {
	raw, fixture := openUserBotMySQLFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = fixture.DBName
	_, err = runner.Apply(ctx, raw)
	must(err)
	env := filepath.Join(t.TempDir(), ".env")
	must(os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\nSAKURA_HOSTED_USERBOTS=true\nSAKURA_MASTER_KEK=v1:synthetic-userbot-process-test-key\n"), 0600))
	s := crashFixtureStore(t, raw, env)
	ident := identity.NewService(s.db, database.DialectMySQL)
	_, err = ident.CreateInviteCode(ctx, "", "FIXTURE-WORKER-CRASH", 1, time.Hour)
	must(err)
	principal, err := ident.ResolveTelegramLogin(ctx, identity.TelegramOIDCProfile{
		TelegramID: 7021, Subject: "fixture-userbot", DisplayName: "Fixture", Locale: "en-US",
	}, "FIXTURE-WORKER-CRASH")
	must(err)
	owner := tenant.WithContext(ctx, tenant.Context{
		TenantID: principal.TenantID, ActorID: principal.UserID, Roles: principal.Roles,
	})
	_, err = s.bill.UpsertSubscription(owner, "pro", time.Now(), nil)
	must(err)
	account, err := s.Enroll(owner, true)
	must(err)
	if worked, err := s.Step(ctx, mockTransport{login: func(c context.Context, _ int64, d Dialog) error {
		if err := d.Guard(c); err != nil {
			return err
		}
		return d.Accept(c, []byte(crashFixtureInitial))
	}}); !worked || err != nil {
		t.Fatalf("seeded account was not ready: %v %v", worked, err)
	}
	repo := tenantstore.NewRepository(s.db)
	community, err := repo.DefaultCommunityID(owner)
	must(err)
	chat, err := repo.BindManagedChat(owner, community, -1000000000000-crashFixturePeer.ID, tenant.ChatTypeChannel, "Fixture", "")
	must(err)
	_, err = s.archive.SetEnabled(owner, *chat, true)
	must(err)
	job, err := s.StartHistory(owner, account, community, chat.ID, 3, 20, true, "")
	must(err)
	if worked, err := s.Step(ctx, mockTransport{read: func(c context.Context, a Access, _ tenant.ManagedChat, _ Peer, _ Job) (Page, []byte, error) {
		if err := a.Guard(c); err != nil {
			return Page{}, nil, err
		}
		return Page{Seen: 1, Offset: 20, Peer: crashFixturePeer}, a.Session, nil
	}}); !worked || err != nil {
		t.Fatalf("first history page was not committed: %v %v", worked, err)
	}
	command := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMySQLHostedUserBotWorkerProcess$")
		cmd.Env = append(os.Environ(),
			"SAKURA_TEST_USERBOT_MODE="+mode, "SAKURA_TEST_USERBOT_DSN="+fixture.FormatDSN(),
			"SAKURA_TEST_USERBOT_CONFIG="+env)
		return cmd
	}
	first := command("crash")
	stdout, err := first.StdoutPipe()
	must(err)
	must(first.Start())
	stopped := false
	defer func() {
		if !stopped {
			_ = first.Process.Kill()
			_ = first.Wait()
		}
	}()
	ready, closed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(closed)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if scanner.Text() == crashFixtureCheckpoint {
				close(ready)
			}
		}
	}()
	select {
	case <-ready:
	case <-closed:
		t.Fatal("first worker exited before saving its checkpoint")
	case <-ctx.Done():
		t.Fatal("first worker did not reach its checkpoint")
	}
	must(first.Process.Kill())
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("first worker did not exit after the crash")
	}
	if err := first.Wait(); err == nil {
		t.Fatal("first worker was expected to exit without releasing its lease")
	}
	stopped = true
	crashedAt := time.Now()
	old := lease{tid: principal.TenantID, owner: principal.UserID, id: account, kind: "ready"}
	var leaseUntil, dbTime int64
	must(raw.QueryRowContext(ctx, "SELECT fence,generation,lease_until,"+s.clockSQL()+" FROM tenant_userbots WHERE tenant_id=? AND id=?",
		old.tid, old.id).Scan(&old.key, &old.generation, &leaseUntil, &dbTime))
	if old.key == "" || leaseUntil <= dbTime {
		t.Fatal("the crashed worker did not leave a live lease")
	}
	if worked, err := s.Step(ctx, mockTransport{}); worked || err != nil {
		t.Fatalf("another worker could claim a live lease: %v %v", worked, err)
	}
	second := command("takeover")
	out, err := second.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte(crashFixtureResumed)) {
		t.Fatalf("standby process did not resume the checkpoint and peer: %v\n%s", err, out)
	}
	var state, box string
	must(raw.QueryRowContext(ctx, "SELECT state FROM userbot_history_jobs WHERE tenant_id=? AND id=?", old.tid, job).Scan(&state))
	stale, err := s.seal(old, "session", []byte("obsolete-checkpoint"))
	must(err)
	if err := s.update(ctx, old, "session_box=?", stale); !errors.Is(err, ErrLease) {
		t.Fatalf("old lease was able to change the checkpoint: %v", err)
	}
	must(raw.QueryRowContext(ctx, "SELECT session_box FROM tenant_userbots WHERE tenant_id=? AND id=?", old.tid, old.id).Scan(&box))
	data, err := s.openBox(old, "session", box)
	if err != nil || state != "completed" || string(data) != crashFixtureUpdated {
		t.Fatalf("unexpected state after takeover: %s %v", state, err)
	}
	t.Logf("standby process resumed after %s with the committed peer and cursor", time.Since(crashedAt).Round(time.Millisecond))
}

// This test is the executable entry point for the isolated worker processes.
func TestMySQLHostedUserBotWorkerProcess(t *testing.T) {
	mode := os.Getenv("SAKURA_TEST_USERBOT_MODE")
	if mode == "" {
		t.Skip("worker subprocess only")
	}
	fixture, err := mysql.ParseDSN(os.Getenv("SAKURA_TEST_USERBOT_DSN"))
	if err != nil || !strings.HasPrefix(fixture.DBName, "sakura_userbot_test_") {
		t.Fatal("worker requires a disposable UserBot schema")
	}
	raw, err := sql.Open("mysql", fixture.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	s := crashFixtureStore(t, raw, os.Getenv("SAKURA_TEST_USERBOT_CONFIG"))
	ctx := t.Context()
	resumed := false
	transport := mockTransport{read: func(c context.Context, a Access, _ tenant.ManagedChat, p Peer, j Job) (Page, []byte, error) {
		if err := a.Guard(c); err != nil {
			return Page{}, nil, err
		}
		if p != crashFixturePeer || j.Offset != 20 {
			return Page{}, nil, errors.New("shared peer or page offset was not recovered")
		}
		switch mode {
		case "crash":
			if string(a.Session) != crashFixtureInitial {
				return Page{}, nil, errors.New("unexpected initial session checkpoint")
			}
			checkpoint, err := newSessionCheckpoint(c, a)
			if err != nil {
				return Page{}, nil, err
			}
			if err := checkpoint.memory.StoreSession(c, []byte(crashFixtureUpdated)); err != nil {
				return Page{}, nil, err
			}
			if err := checkpoint.verifyAndSave(c, func() error { return a.Guard(c) }, true); err != nil {
				return Page{}, nil, err
			}
			fmt.Println(crashFixtureCheckpoint)
			<-c.Done()
			return Page{}, nil, c.Err()
		case "takeover":
			if string(a.Session) != crashFixtureUpdated {
				return Page{}, nil, errors.New("latest verified session was not recovered")
			}
			resumed = true
			return Page{Seen: 1, Done: true, Peer: p}, a.Session, nil
		default:
			return Page{}, nil, errors.New("unknown fixture worker mode")
		}
	}}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		worked, err := s.Step(ctx, transport)
		if err != nil {
			t.Fatal(err)
		}
		if worked {
			if !resumed {
				t.Fatal("worker did not resume the pending history page")
			}
			fmt.Println(crashFixtureResumed)
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}
}
