package agentruntime

import (
	"database/sql"
	"os"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLAgentExecution(t *testing.T) {
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "sakura_agent_test_" + database.NewUUIDv7Hex()
	if _, err = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	}()
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err = runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	s := New(pdb, database.DialectMySQL, nil)
	t.Run("workflow", func(t *testing.T) {
		exerciseAgent(t, seedMySQLAgentTenant(t, db, s, repo, "agent-owner", -1007778880777))
	})
	t.Run("deadline_savepoint", func(t *testing.T) {
		exerciseAgentApprovalDeadline(t, seedMySQLAgentTenant(t, db, s, repo, "agent-deadline", -1007778880780), false, 4)
	})
	t.Run("tenant_isolation", func(t *testing.T) {
		local := seedMySQLAgentTenant(t, db, s, repo, "agent-local", -1007778880778)
		foreign := seedMySQLAgentTenant(t, db, s, repo, "agent-foreign", -1007778880779)
		exerciseAgentTenantIsolation(t, local, foreign)
	})
}

func seedMySQLAgentTenant(t *testing.T, db *sql.DB, s *Store, repo *tenantstore.Repository, slug string, chatID int64) fixture {
	t.Helper()
	ten, comm, err := repo.CreateTenant(t.Context(), slug, "Agent fixture", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{db: db, s: s, tid: ten.ID, cid: comm.ID, owner: database.NewUUIDv7Hex(), operator: database.NewUUIDv7Hex(), admin: database.NewUUIDv7Hex()}
	chat, err := repo.BindManagedChat(f.ctx(f.owner), f.cid, chatID, tenant.ChatTypeChannel, "Agent chat", "")
	if err != nil {
		t.Fatal(err)
	}
	f.asset = chat.ID
	for actor, role := range map[string]string{f.owner: "tenant_owner", f.operator: "community_member", f.admin: "community_member"} {
		if _, err = db.Exec(`INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)`, actor, actor, "Agent fixture"); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, f.tid, actor, role); err != nil {
			t.Fatal(err)
		}
	}
	for actor, role := range map[string]string{f.operator: "operator", f.admin: "community_admin"} {
		if _, err = db.Exec(`INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,?)`, f.tid, actor, f.cid, role); err != nil {
			t.Fatal(err)
		}
	}
	return f
}
