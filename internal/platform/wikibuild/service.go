// Package wikibuild runs billed article generation and independent review for tenant spaces.
package wikibuild

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

var (
	ErrInvalid   = errors.New("invalid wiki build")
	ErrForbidden = errors.New("wiki build not authorized")
	ErrConflict  = errors.New("wiki build request key reused")
	ErrEvidence  = errors.New("wiki evidence changed or unavailable")
	slugPattern  = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
	keyPattern   = regexp.MustCompile("^[A-Za-z0-9._:-]{1,112}$")
	idPattern    = regexp.MustCompile("^[a-f0-9]{32}$")
)

type Route struct {
	Model        string `json:"model"`
	PriceVersion string `json:"price_version,omitempty"`
	CredentialID string `json:"credential_id,omitempty"`
}
type Input struct {
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	AssetID  string `json:"asset_id"`
	Limit    int    `json:"limit"`
	Generate Route  `json:"generate"`
	Review   Route  `json:"review"`
}
type Job struct {
	ReviewSummary json.RawMessage `json:"review_summary,omitempty"`
	ID            string          `json:"id"`
	Slug          string          `json:"slug"`
	Title         string          `json:"title"`
	State         string          `json:"state"`
	Reason        string          `json:"reason,omitempty"`
	RevisionID    string          `json:"revision_id,omitempty"`
	Created       int64           `json:"created_at"`
	Updated       int64           `json:"updated_at"`
}
type Quotes struct {
	Generate *billing.ModelPrice `json:"generate"`
	Review   *billing.ModelPrice `json:"review"`
}
type Models func(stage string) llm.AIConfig
type Service struct {
	signals interface {
		WikiClassification(context.Context, *sql.Tx, string, string, int, string, wikispaces.Evidence) error
	}
	db     *sql.DB
	spaces *wikispaces.Store
	bill   *billing.Service
	vault  *billing.BYOKStore
	models Models
}

func (s *Service) UseWorkflowSignals(signals interface {
	WikiClassification(context.Context, *sql.Tx, string, string, int, string, wikispaces.Evidence) error
}) {
	s.signals = signals
}

func New(db *database.PlatformDB, spaces *wikispaces.Store, bill *billing.Service, vault *billing.BYOKStore, models Models) *Service {
	return &Service{db: db.Raw(), spaces: spaces, bill: bill, vault: vault, models: models}
}

const columns = "id,slug,title,state,reason,revision_id,created_at,updated_at,COALESCE(review_summary,'null')"

func (j *Job) dest() []any {
	return []any{&j.ID, &j.Slug, &j.Title, &j.State, &j.Reason, &j.RevisionID, &j.Created, &j.Updated, &j.ReviewSummary}
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func authorize(ctx context.Context, q rowQuerier, cid, space string, lock bool) (tenant.Context, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || tc.ActorID == "" {
		return tc, ErrForbidden
	}
	stmt := `SELECT m.role FROM tenant_members m JOIN platform_users u ON u.id=m.user_id AND u.status='active'
 JOIN tenants t ON t.id=m.tenant_id AND t.status='active' JOIN wiki_spaces w ON w.tenant_id=t.id
 WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND w.community_id=? AND w.id=? AND w.deleted=FALSE`
	if lock {
		stmt += " FOR SHARE"
	}
	var role string
	e = q.QueryRowContext(ctx, stmt, tc.TenantID, tc.ActorID, cid, space).Scan(&role)
	if errors.Is(e, sql.ErrNoRows) || e == nil && role != tenant.RoleTenantAdmin && role != tenant.RoleTenantOwner {
		return tc, ErrForbidden
	}
	tc.CommunityID = cid
	return tc, e
}
func (s *Service) price(ctx context.Context, stage string) (*billing.ModelPrice, error) {
	cfg := s.models(stage)
	if cfg.Model == "" || cfg.BaseURL == "" || cfg.APIKey == "" {
		return nil, nil
	}
	p, e := s.bill.ActiveModelPrice(ctx, "platform", cfg.Model)
	if errors.Is(e, billing.ErrUnpricedModel) {
		return nil, nil
	}
	return &p, e
}
func (s *Service) Quotes(ctx context.Context, cid, space string) (Quotes, error) {
	tc, e := authorize(ctx, s.db, cid, space, false)
	if e != nil {
		return Quotes{}, e
	}
	ctx = tenant.WithContext(ctx, tc)
	var q Quotes
	if q.Generate, e = s.price(ctx, "generate"); e == nil {
		q.Review, e = s.price(ctx, "review")
	}
	return q, e
}
func (s *Service) verifyRoute(ctx context.Context, stage string, r Route) error {
	if r.Model == "" || strings.TrimSpace(r.Model) != r.Model || len(r.Model) > 128 {
		return ErrInvalid
	}
	if r.CredentialID != "" {
		if !idPattern.MatchString(r.CredentialID) || r.PriceVersion != "" || s.vault == nil {
			return ErrInvalid
		}
		list, e := s.vault.ListCredentials(ctx)
		if e != nil {
			return e
		}
		for _, v := range list {
			if v.ID == r.CredentialID && v.Enabled {
				return nil
			}
		}
		return ErrForbidden
	}
	p, e := s.price(ctx, stage)
	if e != nil {
		return e
	}
	if p == nil {
		return billing.ErrInferenceConfig
	}
	if p.Model != r.Model || p.PriceVersion != r.PriceVersion || r.PriceVersion == "" {
		return billing.ErrPriceChanged
	}
	return nil
}
func (s *Service) List(ctx context.Context, cid, space string) ([]Job, error) {
	tc, e := authorize(ctx, s.db, cid, space, false)
	if e != nil {
		return nil, e
	}
	rows, e := s.db.QueryContext(ctx, "SELECT "+columns+" FROM wiki_space_builds WHERE tenant_id=? AND community_id=? AND space_id=? ORDER BY created_at DESC,id DESC LIMIT 100", tc.TenantID, cid, space)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		var j Job
		if e = rows.Scan(j.dest()...); e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
func (s *Service) Enqueue(ctx context.Context, cid, space, key string, in Input) (Job, error) {
	tc, e := authorize(ctx, s.db, cid, space, false)
	if e != nil {
		return Job{}, e
	}
	ctx = tenant.WithContext(ctx, tc)
	in.Title = strings.TrimSpace(in.Title)
	if !keyPattern.MatchString(key) || len(in.Slug) > 64 || !slugPattern.MatchString(in.Slug) || in.Title == "" || utf8.RuneCountInString(in.Title) > 200 || !idPattern.MatchString(in.AssetID) || in.Limit < 1 || in.Limit > 32 || strings.EqualFold(in.Generate.Model, in.Review.Model) {
		return Job{}, ErrInvalid
	}
	raw, _ := json.Marshal(in)
	inputHash := fmt.Sprintf("%x", sha256.Sum256(raw))
	reqKey := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	find := func(q rowQuerier) (Job, error) {
		var j Job
		var oldHash string
		d := append(j.dest(), &oldHash)
		e := q.QueryRowContext(ctx, "SELECT "+columns+",input_hash FROM wiki_space_builds WHERE tenant_id=? AND community_id=? AND space_id=? AND actor_id=? AND request_key=?", tc.TenantID, cid, space, tc.ActorID, reqKey).Scan(d...)
		if e == nil && oldHash != inputHash {
			return Job{}, ErrConflict
		}
		return j, e
	}
	if j, e := find(s.db); !errors.Is(e, sql.ErrNoRows) {
		return j, e
	}
	if e = s.verifyRoute(ctx, "generate", in.Generate); e != nil {
		return Job{}, e
	}
	if e = s.verifyRoute(ctx, "review", in.Review); e != nil {
		return Job{}, e
	}
	evidence, e := s.spaces.Sources(ctx, cid, space, in.AssetID, in.Limit)
	if e != nil {
		return Job{}, e
	}
	if len(evidence) == 0 {
		return Job{}, ErrEvidence
	}
	for i := range evidence {
		evidence[i].Text = ""
	}
	refs, e := json.Marshal(evidence)
	if e != nil {
		return Job{}, e
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return Job{}, e
	}
	defer tx.Rollback()
	if _, e = authorize(ctx, tx, cid, space, true); e != nil {
		return Job{}, e
	}
	now := time.Now().Unix()
	_, e = tx.ExecContext(ctx, `INSERT INTO wiki_space_builds(id,tenant_id,community_id,space_id,actor_id,request_key,input_hash,slug,title,input_json,evidence_json,state,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,'queued',?,?) ON DUPLICATE KEY UPDATE id=id`, database.NewUUIDv7Hex(), tc.TenantID, cid, space, tc.ActorID, reqKey, inputHash, in.Slug, in.Title, raw, refs, now, now)
	if e != nil {
		return Job{}, e
	}
	j, e := find(tx)
	if e != nil {
		return Job{}, e
	}
	return j, tx.Commit()
}
