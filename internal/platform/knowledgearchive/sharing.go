package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrSharedUnavailable = errors.New("shared embedding service is not configured")
	ErrSharedDenied      = errors.New("shared source is unavailable")
	ErrSharedChanged     = errors.New("sharing authorization changed")
	ErrSharedQuota       = errors.New("shared knowledge daily quota reached")
)

type ShareLimits struct {
	DailyPosts     int   `json:"daily_posts"`
	DailyBytes     int64 `json:"daily_bytes"`
	MaxItems       int   `json:"max_items"`
	MaxBytes       int64 `json:"max_bytes"`
	DailyQuestions int   `json:"daily_questions"`
}

func DefaultShareLimits() ShareLimits {
	return ShareLimits{DailyPosts: 200, DailyBytes: 1 << 20, MaxItems: 5000, MaxBytes: 64 << 20, DailyQuestions: 100}
}

type Sharing struct {
	archive  *Store
	platform *database.PlatformDB
	vectors  vectorstore.Store
	model    vectorstore.Model
	epoch    int64
	embed    func(context.Context, string) ([]float32, error)
	limits   ShareLimits
}

func NewSharing(archive *Store, platform *database.PlatformDB, vectors vectorstore.Store, model vectorstore.Model, epoch int64, embed func(context.Context, string) ([]float32, error), limits ShareLimits) *Sharing {
	return &Sharing{archive: archive, platform: platform, vectors: vectors, model: model, epoch: epoch, embed: embed, limits: limits}
}
func (s *Sharing) Ready() bool {
	return s != nil && s.vectors != nil && s.model.Validate() == nil && s.embed != nil
}

type ShareInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state,omitempty"`
}
type ShareOwnerState struct {
	ShareInfo
	Ready      bool        `json:"ready"`
	Limits     ShareLimits `json:"limits"`
	Indexed    int         `json:"indexed"`
	Bytes      int64       `json:"indexed_bytes"`
	Today      int         `json:"indexed_attempts_today"`
	TodayBytes int64       `json:"input_bytes_today"`
	Skipped    int64       `json:"skipped"`
}

func readGrant(ctx context.Context, q rowQueryer, c tenant.ManagedChat) (ShareInfo, error) {
	row, err := q.QueryRowContext(ctx, `SELECT id,public_name,state FROM shared_knowledge_grants WHERE tenant_id=? AND community_id=? AND managed_chat_id=? ORDER BY active_marker DESC,updated_at DESC,id DESC LIMIT 1`, c.TenantID, c.CommunityID, c.ID)
	if err != nil {
		return ShareInfo{}, err
	}
	var g ShareInfo
	err = row.Scan(&g.ID, &g.Name, &g.State)
	if errors.Is(err, sql.ErrNoRows) {
		g.State = "off"
		err = nil
	}
	return g, err
}
func (s *Sharing) OwnerState(ctx context.Context, c tenant.ManagedChat) (ShareOwnerState, error) {
	var out ShareOwnerState
	if err := validateChat(ctx, c); err != nil {
		return out, err
	}
	g, err := readGrant(ctx, s.archive.db, c)
	if err != nil {
		return out, err
	}
	out = ShareOwnerState{ShareInfo: g, Ready: s.Ready(), Limits: s.limits}
	row, err := s.archive.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(storage_bytes),0) FROM shared_knowledge_refs WHERE tenant_id=? AND grant_id=?`, c.TenantID, g.ID)
	if err != nil {
		return out, err
	}
	if err = row.Scan(&out.Indexed, &out.Bytes); err != nil {
		return out, err
	}
	row, err = s.archive.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(skipped),0) FROM shared_knowledge_indexes WHERE tenant_id=? AND id=?`, c.TenantID, g.ID)
	if err != nil {
		return out, err
	}
	if err = row.Scan(&out.Skipped); err != nil {
		return out, err
	}
	row, err = s.archive.db.QueryRowContext(ctx, `SELECT units,input_bytes FROM shared_knowledge_daily WHERE tenant_id=? AND bucket_id=? AND usage_day=?`, c.TenantID, c.ID, s.archive.now().UTC().Format(time.DateOnly))
	if err != nil {
		return out, err
	}
	err = row.Scan(&out.Today, &out.TodayBytes)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return out, err
}

func (s *Sharing) Consent(ctx context.Context, c tenant.ManagedChat, enabled bool, label, expected string) error {
	if err := validateChat(ctx, c); err != nil {
		return err
	}
	tc, _ := tenant.FromContext(ctx)
	label = strings.TrimSpace(label)
	if enabled && (!s.Ready() || label == "" || SharedText(label) != label || utf8.RuneCountInString(label) > 100 || strings.IndexFunc(label, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0) {
		if !s.Ready() {
			return ErrSharedUnavailable
		}
		return ErrInvalidMutation
	}
	return s.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.archive.lockChat(ctx, tx, c); err != nil {
			return err
		}
		g, err := readGrant(ctx, tx, c)
		if err != nil {
			return err
		}
		if g.ID != expected {
			return ErrSharedChanged
		}
		active := g.State == "pending" || g.State == "approved"
		now := s.archive.now().UnixMilli()
		if !enabled {
			if !active {
				return nil
			}
			_, err = tx.ExecContext(ctx, `UPDATE shared_knowledge_grants SET state='revoked',active_marker=NULL,updated_at=? WHERE tenant_id=? AND id=?`, now, c.TenantID, g.ID)
			return err
		}
		if active {
			if label != g.Name {
				return ErrSharedChanged
			}
			return nil
		}
		st, _, err := readState(ctx, tx, c)
		if err != nil {
			return err
		}
		if !st.Enabled {
			return ErrSharedDenied
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO shared_knowledge_grants (id,tenant_id,community_id,managed_chat_id,public_name,state,active_marker,requested_by,updated_at)
			VALUES(?,?,?,?,?,'pending',1,?,?)`, database.NewUUIDv7Hex(), c.TenantID, c.CommunityID, c.ID, label, tc.ActorID, now)
		return err
	})
}

type ShareApplication struct {
	ShareInfo
	TenantID string `json:"tenant_id"`
}

func (s *Sharing) Applications(ctx context.Context, after, state string) ([]ShareApplication, error) {
	if state == "" {
		state = "pending"
	}
	if state != "pending" && state != "approved" {
		return nil, ErrInvalidMutation
	}
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT id,tenant_id,public_name,state FROM shared_knowledge_grants WHERE state=? AND active_marker=1 AND id>? ORDER BY id LIMIT 51`, state, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ShareApplication, 0)
	for rows.Next() {
		var v ShareApplication
		if err := rows.Scan(&v.ID, &v.TenantID, &v.Name, &v.State); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Sharing) Review(ctx context.Context, id, actor string, approve bool) error {
	if approve && !s.Ready() {
		return ErrSharedUnavailable
	}
	var c tenant.ManagedChat
	// Admins inspect an explicitly proposed label and its routing IDs only.
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id,community_id,managed_chat_id FROM shared_knowledge_grants WHERE id=?`, id).Scan(&c.TenantID, &c.CommunityID, &c.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSharedDenied
	}
	if err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: c.TenantID})
	state := "rejected"
	var marker any
	if approve {
		state = "approved"
		marker = 1
	}
	return s.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		now := s.archive.now().UnixMilli()
		res, err := tx.ExecContext(ctx, `UPDATE shared_knowledge_grants SET state=?,active_marker=?,reviewed_by=?,updated_at=? WHERE tenant_id=? AND id=? AND (state='pending' OR (state='approved' AND ?=FALSE)) AND active_marker=1`, state, marker, actor, now, c.TenantID, id, approve)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			row, err := tx.QueryRowContext(ctx, `SELECT state FROM shared_knowledge_grants WHERE tenant_id=? AND id=?`, c.TenantID, id)
			if err != nil {
				return err
			}
			var actual string
			if err = row.Scan(&actual); err != nil {
				return err
			}
			if actual == state {
				return nil
			}
			return ErrSharedChanged
		}
		if !approve {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO shared_knowledge_indexes(id,tenant_id,community_id,managed_chat_id,model_id,dimension,space_epoch,available_at) VALUES(?,?,?,?,?,?,?,?)`, id, c.TenantID, c.CommunityID, c.ID, s.model.ID, s.model.Dimension, s.epoch, now)
		return err
	})
}

// No cache is authoritative for sharing. Each query joins the live opt-in, approval,
// binding and source archive before looking up either vectors or source content.
const liveGrantJoin = ` FROM shared_knowledge_grants g
	JOIN managed_chats c ON c.id=g.managed_chat_id AND c.tenant_id=g.tenant_id AND c.community_id=g.community_id
	JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id
	JOIN tenants t ON t.id=g.tenant_id
	JOIN shared_knowledge_indexes j ON j.id=g.id AND j.tenant_id=g.tenant_id
	WHERE g.state='approved' AND g.active_marker=1 AND c.enabled=TRUE AND c.chat_type='channel' AND a.enabled=TRUE AND t.status='active' `

func (s *Sharing) Catalog(ctx context.Context, after string) ([]ShareInfo, error) {
	if _, err := tenant.RequireTenantID(ctx); err != nil {
		return nil, err
	}
	if !s.Ready() {
		return nil, ErrSharedUnavailable
	}
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT g.id,g.public_name`+liveGrantJoin+` AND j.model_id=? AND j.dimension=? AND g.id>? ORDER BY g.id LIMIT 51`, s.model.ID, s.model.Dimension, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ShareInfo, 0)
	for rows.Next() {
		var v ShareInfo
		if err := rows.Scan(&v.ID, &v.Name); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Sharing) reserveDaily(ctx context.Context, tx *database.TenantTx, bucket string, bytes, maxBytes int64, maxUnits int) error {
	day := s.archive.now().UTC().Format(time.DateOnly)
	conflict := " ON DUPLICATE KEY UPDATE units=units"
	if s.archive.dialect == database.DialectSQLite {
		conflict = " ON CONFLICT(tenant_id,bucket_id,usage_day) DO NOTHING"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO shared_knowledge_daily(tenant_id,bucket_id,usage_day,units,input_bytes) VALUES(?,?,?,0,0)`+conflict, tx.TenantID(), bucket, day); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE shared_knowledge_daily SET units=units+1,input_bytes=input_bytes+? WHERE tenant_id=? AND bucket_id=? AND usage_day=? AND units<? AND input_bytes<=?`, bytes, tx.TenantID(), bucket, day, maxUnits, maxBytes-bytes)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrSharedQuota
	}
	return err
}
