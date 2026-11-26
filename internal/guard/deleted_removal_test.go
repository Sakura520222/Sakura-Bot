package guard

import (
	"context"
	"errors"
	"testing"
	"time"

	guarddb "github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/gotd/td/tgerr"
)

type cleanupTelegram struct {
	fakeTelegramOps
	mode                                 string
	until                                int64
	started, released, kicked, forbidden int
}

func (f *cleanupTelegram) Ban(context.Context, int64, int64) error {
	f.forbidden++
	return errors.New("permanent ban forbidden")
}
func (f *cleanupTelegram) RevokeMessagesViaBotAPI(context.Context, string, int64, int64) error {
	f.forbidden++
	return errors.New("second ban forbidden")
}
func (f *cleanupTelegram) SetRights(_ context.Context, _ int64, _ int64, r mtproto.BannedRights) error {
	f.started++
	f.until = r.UntilDate
	if !r.ViewMessages || r.UntilDate < time.Now().Add(time.Minute).Unix() || r.UntilDate > time.Now().Add(time.Hour).Unix() {
		f.forbidden++
		return errors.New("unbounded kick")
	}
	if f.mode == "ban-unknown" {
		return context.DeadlineExceeded
	}
	return nil
}
func (f *cleanupTelegram) Unban(context.Context, int64, int64) error {
	f.released++
	if f.mode == "unban-unknown" {
		return context.DeadlineExceeded
	}
	return nil
}
func (f *cleanupTelegram) KickBasicGroup(context.Context, int64, int64) error { f.kicked++; return nil }
func (f *cleanupTelegram) Permissions(_ context.Context, _ int64, user int64) (*mtproto.ParticipantPermissions, error) {
	p := &mtproto.ParticipantPermissions{UserID: user, IsMember: true}
	if f.mode == "already-admin" {
		p.IsAdmin = true
		return p, nil
	}
	if f.started == 0 && f.kicked == 0 {
		return p, nil
	}
	if f.kicked > 0 || f.released > 0 {
		if f.mode == "still-member" {
			return p, nil
		}
		return nil, tgerr.New(400, "USER_NOT_PARTICIPANT")
	}
	p.IsBanned = true
	p.IsMember = false
	p.KickedBy = f.BotID()
	p.BannedRights = mtproto.BannedRights{ViewMessages: true, UntilDate: f.until}
	if f.mode == "foreign-ban" {
		p.KickedBy++
	}
	return p, nil
}
func TestMySQLDeletedCleanupReceipts(t *testing.T) {
	repo := isolatedGuardRepository(t)
	const super = int64(-1000000000123)
	for _, tc := range []struct {
		mode, state, job     string
		chat                 int64
		start, release, kick int
	}{
		{"confirmed", "removed", "completed", super, 1, 1, 0},
		{"basic", "removed", "completed", -22, 0, 0, 1},
		{"ban-unknown", "review", "partial", super, 1, 0, 0},
		{"foreign-ban", "review", "partial", super, 1, 0, 0},
		{"unban-unknown", "review", "partial", super, 1, 1, 0},
		{"still-member", "review", "partial", super, 1, 1, 0},
		{"already-admin", "skipped", "completed", super, 0, 0, 0},
		{"lost-db-ack", "review", "partial", super, 1, 1, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx := t.Context()
			fake := &cleanupTelegram{mode: tc.mode}
			fake.botID = 99
			service := &Service{repo: repo, ops: fake}
			worker := NewDeletedUserCleanup(service, nil)
			var id string
			e := repo.Reader(ctx, func(st *guarddb.Store) error {
				job, e := st.CreateDeletedCleanupJob(ctx, 99, "admin", newUUIDHex(), []map[string]any{{"chat_id": tc.chat, "status": "removing"}}, []int64{tc.chat}, "manual")
				if e != nil {
					return e
				}
				id = rowStr(job, "id")
				return st.AddDeletedCleanupCandidates(ctx, id, tc.chat, []guarddb.DeletedUserCandidate{{UserID: 200}})
			})
			if e != nil {
				t.Fatal(e)
			}
			if tc.mode == "lost-db-ack" {
				_, e = repo.DB.Exec(`CREATE TRIGGER fixture_lost_cleanup_ack BEFORE UPDATE ON moderation_deleted_cleanup_items FOR EACH ROW BEGIN IF NEW.status='removed' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic lost receipt'; END IF; END`)
				if e != nil {
					t.Fatal(e)
				}
				defer repo.DB.Exec("DROP TRIGGER fixture_lost_cleanup_ack")
			}
			for range 3 {
				worker.Step(ctx)
			}
			var state, jobState string
			e = repo.DB.QueryRow("SELECT i.status,j.status FROM moderation_deleted_cleanup_items i JOIN moderation_deleted_cleanup_jobs j ON j.id=i.job_id WHERE i.job_id=? AND i.chat_id=? AND i.user_id=200", id, tc.chat).Scan(&state, &jobState)
			if e != nil || state != tc.state || jobState != tc.job || fake.started != tc.start || fake.released != tc.release || fake.kicked != tc.kick || fake.forbidden != 0 {
				t.Fatalf("result %s/%s calls temp=%d unban=%d basic=%d forbidden=%d: %v", state, jobState, fake.started, fake.released, fake.kicked, fake.forbidden, e)
			}
		})
	}
}
