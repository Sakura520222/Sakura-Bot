package distribution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrSmartConsent = errors.New("active AI billing authorization required")
var ErrSmartUnconfirmed = errors.New("smart rewrite has no replayable result")
var ErrSmartOutput = errors.New("smart rewrite cannot fit Telegram message")
var ErrSmartLimit = errors.New("daily rewrite limit reached")

type SmartPolicy struct {
	Owner           string `json:"authorized_by,omitempty"`
	Model           string `json:"model"`
	PriceVersion    string `json:"price_version,omitempty"`
	CredentialID    string `json:"credential_id,omitempty"`
	Instruction     string `json:"instruction"`
	DailyLimit      int    `json:"daily_limit"`
	DailyTokenAlert *int64 `json:"daily_token_alert,omitempty"`
}

func (p SmartPolicy) valid() bool {
	return (p.DailyTokenAlert == nil || *p.DailyTokenAlert >= 0 && *p.DailyTokenAlert <= (1<<53)-1) &&
		p.DailyLimit >= 1 && p.DailyLimit <= 1000 && strings.TrimSpace(p.Instruction) != "" && utf8.RuneCountInString(p.Instruction) <= 512 &&
		strings.TrimSpace(p.Model) != "" && len(p.Model) <= 128 &&
		((p.CredentialID != "" && len(p.CredentialID) <= 32 && p.PriceVersion == "") ||
			(p.CredentialID == "" && p.PriceVersion != "" && len(p.PriceVersion) <= 32))
}

// Re-check the paying owner's live membership, account opt-in and pinned quote
// or tenant-owned credential. This also guards cached output before delivery.
func (s *Store) smartAuthorized(ctx context.Context, tx *database.TenantTx, r Rule) error {
	p := r.Smart
	if p == nil || !p.valid() || p.Owner == "" {
		return ErrSmartConsent
	}
	if r.External != nil {
		allowed, err := s.externalCollector(ctx, tx, r.Tenant, r.External, "")
		if err != nil {
			return err
		}
		if !allowed {
			return ErrSmartConsent
		}
	}
	lock := ""
	if s.dialect == database.DialectMySQL {
		lock = " FOR SHARE"
	}
	row, err := tx.QueryRowContext(ctx, `SELECT m.user_id FROM tenant_members m JOIN platform_users u ON u.id=m.user_id AND u.status='active'
	JOIN billing_accounts a ON a.tenant_id=m.tenant_id AND a.ai_enabled=TRUE
	WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND m.role='tenant_owner'`+lock, r.Tenant, p.Owner)
	if err != nil {
		return err
	}
	var value string
	if err = row.Scan(&value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSmartConsent
		}
		return err
	}
	if p.CredentialID != "" {
		row, err = tx.QueryRowContext(ctx, `SELECT id FROM ai_byok_credentials WHERE tenant_id=? AND id=? AND enabled=TRUE`+lock, r.Tenant, p.CredentialID)
	} else {
		row, err = tx.QueryRowContext(ctx, `SELECT p.price_version FROM billing_accounts a JOIN model_prices p ON p.provider='platform' AND p.model=? AND p.active=TRUE WHERE a.tenant_id=? ORDER BY p.created_at DESC,p.id DESC LIMIT 1`+lock, p.Model, r.Tenant)
	}
	if err != nil {
		return err
	}
	if err = row.Scan(&value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSmartConsent
		}
		return err
	}
	if p.CredentialID == "" && value != p.PriceVersion {
		return ErrSmartConsent
	}
	return nil
}

func smartContext(ctx context.Context, b Batch) context.Context {
	var owner string
	if b.Rule.Smart != nil {
		owner = b.Rule.Smart.Owner
	}
	return tenant.WithContext(ctx, tenant.Context{TenantID: b.Rule.Tenant, CommunityID: b.Rule.Community, ActorID: owner})
}

// The rule id is visible in the usage ledger even after the rule is removed.
// Same-version deliveries may have different transport update IDs.
func smartKey(r Rule, m Mapping) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s", m.ID, m.Changed, m.Desired.hash())))
	return "forward:" + r.ID + ":" + hex.EncodeToString(h[:])
}
func policyDigest(p *SmartPolicy) string {
	// Operational limits and notices do not change editorial authorization.
	policy := *p
	policy.DailyLimit = 0
	policy.DailyTokenAlert = nil
	b, _ := json.Marshal(policy)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (s *Store) smartCapacity(ctx context.Context, tx *database.TenantTx, r Rule) error {
	row, err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM forward_smart_versions WHERE tenant_id=? AND rule_id=? AND utc_day=?`, r.Tenant, r.ID, s.now().UTC().Unix()/86400)
	if err != nil {
		return err
	}
	var n int
	if err = row.Scan(&n); err != nil {
		return err
	}
	if n >= r.Smart.DailyLimit {
		return ErrSmartLimit
	}
	return nil
}

type Rewrite func(context.Context, Rule, Content, string, func(context.Context) error) (string, error)

// PrepareSmart leases the exact source version before the model boundary and
// records the result before the Telegram send fence. A crash between these two
// receipts can lose availability but cannot repeat a submitted model request.
func (s *Store) PrepareSmart(ctx context.Context, b *Batch, rewrite Rewrite) error {
	if rewrite == nil || b.Rule.Smart == nil {
		return ErrSmartConsent
	}
	ctx = smartContext(ctx, *b)
	for i := range b.Items {
		m := &b.Items[i]
		if m.Deleted {
			continue
		}
		if m.Desired.Protected || m.Desired.Kind == "" {
			return ErrConflict
		}
		if strings.TrimSpace(m.Desired.Text) == "" {
			continue
		}
		key := smartKey(b.Rule, *m)
		digest := policyDigest(b.Rule.Smart)
		var output string
		var cached bool
		authorized := func(c context.Context, tx *database.TenantTx) error {
			ok, err := s.validateBatch(c, tx, *b, "working")
			if err != nil {
				return err
			}
			if !ok {
				return ErrConflict
			}
			return s.smartAuthorized(c, tx, b.Rule)
		}
		err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
			if err := authorized(ctx, tx); err != nil {
				return err
			}
			row, err := tx.QueryRowContext(ctx, `SELECT policy_hash,state,output_text FROM forward_smart_versions WHERE tenant_id=? AND rule_id=? AND mapping_id=? AND billing_key=?`, b.Rule.Tenant, b.Rule.ID, m.ID, key)
			if err != nil {
				return err
			}
			var storedDigest, state string
			if err = row.Scan(&storedDigest, &state, &output); errors.Is(err, sql.ErrNoRows) {
				return s.smartCapacity(ctx, tx, b.Rule)
			} else if err != nil {
				return err
			}
			if state == "invalid" {
				return ErrSmartOutput
			}
			if state != "ready" || digest != storedDigest || output == "" {
				return ErrSmartUnconfirmed
			}
			cached = true
			return nil
		})
		if err != nil {
			return err
		}
		if !cached {
			output, err = rewrite(ctx, b.Rule, m.Desired, key, func(call context.Context) error {
				return s.scoped.WithTenantTx(call, nil, func(tx *database.TenantTx) error {
					if err := authorized(call, tx); err != nil {
						return err
					}
					if err := s.smartCapacity(call, tx, b.Rule); err != nil {
						return err
					}
					_, err := tx.ExecContext(call, `INSERT INTO forward_smart_versions(tenant_id,rule_id,mapping_id,billing_key,policy_hash,utc_day,state,output_text) VALUES(?,?,?,?,?,?,'submitted','')`, b.Rule.Tenant, b.Rule.ID, m.ID, key, digest, s.now().UTC().Unix()/86400)
					return err
				})
			})
			if err != nil {
				return err
			}
			output = strings.TrimSpace(output)
			state := "ready"
			if output == "" || !m.Desired.fitsText(output) {
				state = "invalid"
				output = ""
			}
			err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
				if err := authorized(ctx, tx); err != nil {
					return err
				}
				res, err := tx.ExecContext(ctx, `UPDATE forward_smart_versions SET state=?,output_text=? WHERE tenant_id=? AND rule_id=? AND mapping_id=? AND billing_key=? AND state='submitted'`, state, output, b.Rule.Tenant, b.Rule.ID, m.ID, key)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err == nil && n != 1 {
					return ErrSmartUnconfirmed
				}
				return err
			})
			if err != nil {
				return err
			}
			if state != "ready" {
				return ErrSmartOutput
			}
		}
		m.Desired.Text = output
		m.Desired.Entities = nil
	}
	return nil
}
