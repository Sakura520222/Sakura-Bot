// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"time"
)

var ErrRule = errors.New("invalid distribution rule")
var ErrCycle = errors.New("distribution route would form a cycle")
var ErrConflict = errors.New("distribution state changed")
var ErrMissing = errors.New("distribution resource unavailable")

type Store struct {
	db                *database.PlatformDB
	scoped            *database.ScopedDB
	dialect           database.Dialect
	admit             func(context.Context, *database.TenantTx) error
	now               func() time.Time
	originalUserBot   func() bool
	originalMedia     bool
	footerBotUsername func() string
	originalAdmin     bool
}

func New(db *database.PlatformDB, d database.Dialect, admit func(context.Context, *database.TenantTx) error) *Store {
	return &Store{db: db, scoped: db.Scoped(), dialect: d, admit: admit, now: time.Now}
}

// UseOriginalUserBot supplies the established account of the in-place service.
func (s *Store) UseOriginalUserBot(connected func() bool)    { s.originalUserBot = connected }
func (s *Store) UseFooterBotUsername(username func() string) { s.footerBotUsername = username }

func (s *Store) EnableOriginalMediaRelay() { s.originalMedia = true }

// AllowOriginalAdmin recognizes the authenticated local administrator in the in-place runtime.
func (s *Store) AllowOriginalAdmin() { s.originalAdmin = true }

func (s *Store) lockSuffix() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

type Rule struct {
	ID                   string                `json:"id"`
	Tenant               string                `json:"-"`
	Community            string                `json:"community_id"`
	Source               string                `json:"source_asset"`
	External             *ExternalSource       `json:"external_source,omitempty"`
	Target               string                `json:"target_asset"`
	Mode                 string                `json:"mode"`
	Edits                bool                  `json:"sync_edits"`
	Delete               string                `json:"delete_policy"`
	Enabled              bool                  `json:"enabled"`
	Since                int64                 `json:"enabled_since"`
	Revision             int64                 `json:"revision"`
	SourceChat           int64                 `json:"source_chat_id"`
	TargetChat           int64                 `json:"target_chat_id"`
	SourceUsername       string                `json:"-"`
	SourceTitle          string                `json:"-"`
	TargetUsername       string                `json:"-"`
	TargetTitle          string                `json:"-"`
	FooterBotUsername    string                `json:"-"`
	Locale               string                `json:"-"`
	Smart                *SmartPolicy          `json:"smart,omitempty"`
	Filters              *RuleFilters          `json:"filters,omitempty"`
	Reconciliation       *ReconciliationStatus `json:"reconciliation,omitempty"`
	TargetReconciliation *ReconciliationStatus `json:"target_reconciliation,omitempty"`
	Consent              bool                  `json:"-"`
}

const ruleSelect = `SELECT r.id,r.tenant_id,r.community_id,COALESCE(r.source_asset,''),r.target_asset,r.mode,r.sync_edits,r.delete_policy,r.enabled,r.enabled_since,r.revision,
 COALESCE(src.telegram_chat_id,ext.telegram_chat_id),t.telegram_chat_id,(SELECT co.locale FROM communities co WHERE co.tenant_id=r.tenant_id AND co.id=r.community_id),
 COALESCE((SELECT p.policy_json FROM forward_smart_policies p WHERE p.tenant_id=r.tenant_id AND p.rule_id=r.id),''),
 COALESCE(ext.id,''),COALESCE(ext.username,''),COALESCE(ext.title,''),COALESCE(r.source_userbot,''),COALESCE(r.source_edge,''),COALESCE(r.filters_json,''),
 COALESCE(src.username,''),COALESCE(src.title,''),COALESCE(t.username,''),COALESCE(t.title,'')
 FROM forwarding_rules r` + sourceJoins + `
 JOIN managed_chats t ON t.id=r.target_asset AND t.tenant_id=r.tenant_id AND t.community_id=r.community_id AND t.enabled=TRUE AND t.chat_type='channel'
 AND r.replaced_by='' AND EXISTS (SELECT 1 FROM tenants tn WHERE tn.id=r.tenant_id AND tn.status='active') AND ` + usableSource

type scanner interface{ Scan(...any) error }

func (s *Store) scanRule(row scanner) (Rule, error) {
	var r Rule
	var ext ExternalSource
	var policy, filters string
	err := row.Scan(&r.ID, &r.Tenant, &r.Community, &r.Source, &r.Target, &r.Mode, &r.Edits, &r.Delete, &r.Enabled, &r.Since, &r.Revision,
		&r.SourceChat, &r.TargetChat, &r.Locale, &policy, &ext.ID, &ext.Username, &ext.Title, &ext.UserBot, &ext.Edge, &filters,
		&r.SourceUsername, &r.SourceTitle, &r.TargetUsername, &r.TargetTitle)
	if ext.ID != "" {
		ext.ChatID = r.SourceChat
		r.External = &ext
	}
	if err == nil && policy != "" {
		err = json.Unmarshal([]byte(policy), &r.Smart)
		if r.Smart != nil {
			r.Smart.DailyLimit = 0
		}
	}
	if err == nil && filters != "" {
		err = json.Unmarshal([]byte(filters), &r.Filters)
		if r.Filters != nil {
			r.Filters.Footer = normalizeDefaultFooter(r.Filters.Footer)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrMissing
	}
	if err == nil && s.footerBotUsername != nil {
		r.FooterBotUsername = s.footerBotUsername()
	}
	return r, err
}
func (s *Store) locked(ctx context.Context, tx *database.TenantTx, c, id string) (Rule, error) {
	return s.lockedRule(ctx, tx, c, id, s.lockSuffix())
}

func (s *Store) lockedForDelivery(ctx context.Context, tx *database.TenantTx, c, id string) (Rule, error) {
	if s.dialect == database.DialectMySQL {
		// Different destinations can read the same source binding during a send.
		return s.lockedRule(ctx, tx, c, id, " FOR UPDATE OF r,t FOR SHARE OF src,ext")
	}
	return s.locked(ctx, tx, c, id)
}

func (s *Store) lockedRule(ctx context.Context, tx *database.TenantTx, c, id, locks string) (Rule, error) {
	tid, _ := tenant.RequireTenantID(ctx)
	row, err := tx.QueryRowContext(ctx, ruleSelect+" WHERE r.tenant_id=? AND r.community_id=? AND r.id=?"+locks, tid, c, id)
	if err != nil {
		return Rule{}, err
	}
	return s.scanRule(row)
}
func (s *Store) Get(ctx context.Context, c, id string) (Rule, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return Rule{}, err
	}
	row, err := s.scoped.QueryRowContext(ctx, ruleSelect+" WHERE r.tenant_id=? AND r.community_id=? AND r.id=?", tid, c, id)
	if err != nil {
		return Rule{}, err
	}
	return s.scanRule(row)
}
func (s *Store) List(ctx context.Context, c string) ([]Rule, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.scoped.QueryContext(ctx, ruleSelect+" WHERE r.tenant_id=? AND r.community_id=? ORDER BY r.id", tid, c)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rule{}
	for rows.Next() {
		r, err := s.scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		if err := s.loadReconciliation(ctx, tid, c, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func valid(r Rule) bool {
	mode := r.Mode == "smart" || (r.Mode == "copy" || r.Mode == "native") && r.Smart == nil
	policy := r.Delete == "mark" || r.Delete == "delete" || r.Delete == "keep"
	if !mode || !policy || r.Target == "" {
		return false
	}
	if r.External != nil {
		return r.Source == "" && validExternal(*r.External) && (r.Mode != "native" || r.External.UserBot != "")
	}
	return r.Source != "" && r.Source != r.Target
}
func (s *Store) Save(ctx context.Context, c string, r Rule) (Rule, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return Rule{}, err
	}
	if !valid(r) || r.Revision < 0 || c == "" {
		return Rule{}, ErrRule
	}
	if r.External != nil && r.External.UserBot == OriginalUserBotID &&
		(tc.TenantID != tenant.DefaultTenantID || c != tenant.DefaultCommunityID) {
		return Rule{}, ErrMissing
	}
	var filters string
	if r.Filters != nil {
		if _, err := compileFilters(r.Filters); err != nil {
			return Rule{}, err
		}
		if _, err := compileOutput(r.Mode, r.Filters); err != nil {
			return Rule{}, err
		}
		data, err := json.Marshal(r.Filters)
		if err != nil {
			return Rule{}, err
		}
		filters = string(data)
	}
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		var previousAlert *int64
		var current Rule
		replacement := ""
		if r.ID != "" {
			// Serialize graph mutations with new-rule admission.
			active, err := tx.QueryRowContext(ctx, "SELECT id AS tenant_id FROM tenants WHERE id=? AND status='active'"+s.lockSuffix(), tc.TenantID)
			if err != nil {
				return err
			}
			var id string
			if err := active.Scan(&id); err != nil {
				return err
			}
			current, err = s.locked(ctx, tx, c, r.ID)
			if err != nil {
				return err
			}
			if r.Revision != current.Revision {
				return ErrConflict
			}
			if current.Smart != nil {
				previousAlert = current.Smart.DailyTokenAlert
			}
			if current.RequiresReview() {
				if err := s.invalidateReviews(ctx, tx, current, ""); err != nil {
					return err
				}
			}
			if r.Source != current.Source || r.Target != current.Target || r.Mode != current.Mode || !sameCollector(r.External, current.External) {
				if r.Filters == nil && current.Filters != nil {
					if _, err := compileOutput(r.Mode, current.Filters); err != nil {
						return err
					}
					buf, err := json.Marshal(current.Filters)
					if err != nil {
						return err
					}
					filters = string(buf)
				}
				replacement = database.NewUUIDv7Hex()
				if err := s.archiveRule(ctx, tx, current, replacement, tc.ActorID); err != nil {
					return err
				}
			}
		}
		if r.ID == "" || replacement != "" {
			if replacement == "" {
				if r.Revision != 0 || s.admit == nil {
					return ErrRule
				}
				// Admission locks the tenant, serializing quota and graph mutations.
				if err := s.admit(ctx, tx); err != nil {
					return err
				}
			}
			target, err := routeChannel(ctx, tx, tc.TenantID, c, r.Target)
			if err != nil {
				return err
			}
			var source int64
			var external, account, edge string
			if r.External != nil {
				info := *r.External
				if err = s.saveExternalSource(ctx, tx, tc, c, &info); err != nil {
					return err
				}
				source, external, account, edge = info.ChatID, info.ID, info.UserBot, info.Edge
			} else if source, err = routeChannel(ctx, tx, tc.TenantID, c, r.Source); err != nil {
				return err
			}
			if err = checkRoute(ctx, tx, tc.TenantID, c, source, target); err != nil {
				return err
			}
			r.ID = replacement
			if r.ID == "" {
				r.ID = database.NewUUIDv7Hex()
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO forwarding_rules(id,tenant_id,community_id,source_asset,external_source,source_userbot,source_edge,target_asset,mode,sync_edits,delete_policy,enabled,enabled_since,revision,created_by,updated_by,filters_json)
        VALUES(?,?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?,?,?,?,?,?,?,?,?,NULLIF(?,''))`,
				r.ID, tc.TenantID, c, r.Source, external, account, edge, r.Target, r.Mode, r.Edits, r.Delete, r.Enabled, s.now().Unix(), r.Revision+1, tc.ActorID, tc.ActorID, filters)
			if err != nil {
				return err
			}
		} else {
			if current.External != nil && r.Enabled && !current.Enabled {
				allowed, err := s.externalCollector(ctx, tx, tc.TenantID, current.External, tc.ActorID)
				if err != nil {
					return err
				}
				if !allowed {
					return ErrMissing
				}
			}
			since := current.Since
			if r.Enabled && !current.Enabled {
				since = s.now().Unix()
			}
			_, err = tx.ExecContext(ctx, `UPDATE forwarding_rules SET enabled=?,enabled_since=?,sync_edits=?,delete_policy=?,revision=revision+1,updated_by=?,
          filters_json=COALESCE(NULLIF(?,''),filters_json)
          WHERE tenant_id=? AND community_id=? AND id=?`, r.Enabled, since, r.Edits, r.Delete, tc.ActorID, filters, tc.TenantID, c, r.ID)
			if err != nil {
				return err
			}
			if !r.Enabled {
				if err := s.pauseRule(ctx, tx, current); err != nil {
					return err
				}
			}
		}
		if r.Mode == "smart" && r.Enabled {
			if !r.Consent || r.Smart == nil || !r.Smart.valid() {
				return ErrSmartConsent
			}
			if tc.ActorID == tenant.LegacyAdminActorID && !tc.HasRole(tenant.RolePlatformOwner) {
				return ErrSmartConsent
			}
			policy := *r.Smart
			policy.DailyLimit = 0
			if policy.DailyTokenAlert == nil {
				policy.DailyTokenAlert = previousAlert
			}
			policy.Owner = tc.ActorID
			r.Smart = &policy
			r.Tenant = tc.TenantID
			r.Community = c
			if err = s.smartAuthorized(ctx, tx, r); err != nil {
				return err
			}
			buf, err := json.Marshal(r.Smart)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM forward_smart_policies WHERE tenant_id=? AND rule_id=?`, tc.TenantID, r.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO forward_smart_policies(tenant_id,rule_id,policy_json) VALUES(?,?,?)`, tc.TenantID, r.ID, string(buf)); err != nil {
				return err
			}
		} else if r.Mode == "smart" && replacement != "" && current.Smart != nil {
			buf, err := json.Marshal(current.Smart)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO forward_smart_policies(tenant_id,rule_id,policy_json) VALUES(?,?,?)`, tc.TenantID, r.ID, string(buf)); err != nil {
				return err
			}
		}
		r, err = s.locked(ctx, tx, c, r.ID)
		return err
	})
	return r, err
}

func sameCollector(a, b *ExternalSource) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ChatID == b.ChatID && a.UserBot == b.UserBot && a.Edge == b.Edge
}

func (s *Store) pauseRule(ctx context.Context, tx *database.TenantTx, r Rule) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM forward_reconciliation WHERE tenant_id=? AND community_id=? AND rule_id=?`, r.Tenant, r.Community, r.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='paused',reason_code='rule_paused',lease_id='',desired_json='',media_pending=FALSE,media_asset=''
WHERE tenant_id=? AND community_id=? AND rule_id=? AND sync_status IN ('pending','working','failed')`, r.Tenant, r.Community, r.ID)
	return err
}

func (s *Store) archiveRule(ctx context.Context, tx *database.TenantTx, r Rule, successorID, actor string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE forwarding_rules SET replaced_by=?,enabled=FALSE,updated_by=?,revision=revision+1
WHERE tenant_id=? AND community_id=? AND id=?`, successorID, actor, r.Tenant, r.Community, r.ID); err != nil {
		return err
	}
	if err := s.pauseRule(ctx, tx, r); err != nil {
		return err
	}
	// A previously fenced send can have an unknown Telegram outcome.
	_, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='unknown',reason_code='partial_or_missing_receipt',lease_id=''
WHERE tenant_id=? AND community_id=? AND rule_id=? AND sync_status='sending'`, r.Tenant, r.Community, r.ID)
	return err
}

func sameExternalSource(a, b *ExternalSource) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID == b.ID && a.UserBot == b.UserBot && a.Edge == b.Edge && a.ChatID == b.ChatID
}

func routeChannel(ctx context.Context, tx *database.TenantTx, tid, community, id string) (int64, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT telegram_chat_id FROM managed_chats
 WHERE tenant_id=? AND community_id=? AND id=? AND enabled=TRUE AND chat_type='channel'`, tid, community, id)
	if err != nil {
		return 0, err
	}
	var chat int64
	err = row.Scan(&chat)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrMissing
	}
	return chat, err
}

func checkRoute(ctx context.Context, tx *database.TenantTx, tid, c string, src, dst int64) error {
	if src == dst {
		return ErrCycle
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(src.telegram_chat_id,ext.telegram_chat_id),t.telegram_chat_id
 FROM forwarding_rules r
 LEFT JOIN managed_chats src ON src.id=r.source_asset AND src.tenant_id=r.tenant_id AND src.community_id=r.community_id
 LEFT JOIN external_source_chats ext ON ext.id=r.external_source AND ext.tenant_id=r.tenant_id AND ext.community_id=r.community_id
 JOIN managed_chats t ON t.id=r.target_asset AND t.tenant_id=r.tenant_id AND t.community_id=r.community_id
 WHERE r.tenant_id=? AND r.community_id=? AND r.replaced_by='' AND (src.id IS NOT NULL OR ext.telegram_chat_id IS NOT NULL)`, tid, c)
	if err != nil {
		return err
	}
	defer rows.Close()
	edges := map[int64][]int64{}
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		if a == src && b == dst {
			return ErrConflict
		}
		edges[a] = append(edges[a], b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	queue := []int64{dst}
	seen := map[int64]bool{}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		if at == src {
			return ErrCycle
		}
		if !seen[at] {
			seen[at] = true
			queue = append(queue, edges[at]...)
		}
	}
	return nil
}
func (s *Store) Remove(ctx context.Context, c, id string, rev int64) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.locked(ctx, tx, c, id)
		if err != nil {
			return err
		}
		if r.Revision != rev {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM forwarding_rules WHERE tenant_id=? AND community_id=? AND id=?`, tid, c, id)
		return err
	})
}
