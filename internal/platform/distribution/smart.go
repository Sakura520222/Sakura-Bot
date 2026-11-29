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

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrSmartConsent = errors.New("active AI billing authorization required")
var ErrSmartUnconfirmed = errors.New("smart rewrite has no replayable result")
var ErrSmartOutput = errors.New("smart rewrite cannot fit Telegram message")

type SmartPolicy struct {
	Owner        string `json:"authorized_by,omitempty"`
	Model        string `json:"model"`
	PriceVersion string `json:"price_version,omitempty"`
	CredentialID string `json:"credential_id,omitempty"`
	Instruction  string `json:"instruction"`
	// DailyLimit is kept for older clients and persisted receipt hashes.
	DailyLimit      int    `json:"daily_limit"`
	DailyTokenAlert *int64 `json:"daily_token_alert,omitempty"`
	ProviderID      string `json:"provider_id,omitempty"`
}

func (p SmartPolicy) valid() bool {
	return (p.DailyTokenAlert == nil || *p.DailyTokenAlert >= 0 && *p.DailyTokenAlert <= (1<<53)-1) &&
		strings.TrimSpace(p.Instruction) != "" &&
		strings.TrimSpace(p.Model) != "" && len(p.Model) <= 128 && len(p.ProviderID) <= 64 &&
		((p.CredentialID != "" && len(p.CredentialID) <= 32 && p.PriceVersion == "" && p.ProviderID == "") ||
			(p.CredentialID == "" && len(p.PriceVersion) <= 32))
}

// Re-check the grant owner, account opt-in and pinned quote or tenant-owned credential.
// This also guards cached output before delivery.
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
	unpriced := p.CredentialID == "" && p.PriceVersion == ""
	ruleOptIn := p.PriceVersion == ""
	var row *sql.Row
	var err error
	if p.Owner == tenant.LegacyAdminActorID {
		if !s.originalAdmin || r.Tenant != tenant.DefaultTenantID || r.Community != tenant.DefaultCommunityID {
			return ErrSmartConsent
		}
		row, err = tx.QueryRowContext(ctx, `SELECT t.id AS tenant_id FROM tenants t LEFT JOIN billing_accounts a ON a.tenant_id=t.id
		WHERE t.id=? AND t.status='active' AND (a.ai_enabled=TRUE OR ?)`+lock, r.Tenant, ruleOptIn)
	} else {
		row, err = tx.QueryRowContext(ctx, `SELECT m.user_id FROM tenant_members m JOIN platform_users u ON u.id=m.user_id AND u.status='active'
	LEFT JOIN billing_accounts a ON a.tenant_id=m.tenant_id
	WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND m.role='tenant_owner'
	AND (a.ai_enabled=TRUE OR ?)`+lock, r.Tenant, p.Owner, ruleOptIn)
	}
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
		row, err = tx.QueryRowContext(ctx, `SELECT p.price_version FROM communities c JOIN model_prices p ON p.provider='platform' AND p.model=? AND p.active=TRUE
		WHERE c.tenant_id=? AND c.id=? ORDER BY p.created_at DESC,p.id DESC LIMIT 1`+lock, p.Model, r.Tenant, r.Community)
	}
	if err != nil {
		return err
	}
	if err = row.Scan(&value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if unpriced {
				return nil
			}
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
		if len(m.Desired.Rich) != 0 {
			// Text-entity rewriting has no mapping back to nested Rich blocks.
			continue
		}
		if len(m.Desired.Entities) != 0 && !markRewriteText(m.Desired).valid {
			continue
		}
		key := smartKey(b.Rule, *m)
		digest := policyDigest(b.Rule.Smart)
		var output, state string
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
			var storedDigest string
			if err = row.Scan(&storedDigest, &state, &output); errors.Is(err, sql.ErrNoRows) {
				return nil
			} else if err != nil {
				return err
			}
			if state == "invalid" {
				return ErrSmartOutput
			}
			if (state != "ready" && state != readyRichRewrite) || digest != storedDigest || output == "" {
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
					_, err := tx.ExecContext(call, `INSERT INTO forward_smart_versions(tenant_id,rule_id,mapping_id,billing_key,policy_hash,utc_day,state,output_text) VALUES(?,?,?,?,?,?,'submitted','')`, b.Rule.Tenant, b.Rule.ID, m.ID, key, digest, s.now().UTC().Unix()/86400)
					return err
				})
			})
			if err != nil {
				return err
			}
			rewritten := formatRewrite(m.Desired, output)
			if strings.TrimSpace(rewritten.Text) == "" || !m.Desired.fitsText(rewritten.Text) ||
				!ValidTextEntities(rewritten.Text, rewritten.Entities) {
				state = "invalid"
				output = ""
			} else {
				state, output = saveRewriteText(rewritten)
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
			if state == "invalid" {
				return ErrSmartOutput
			}
		}
		resolved, ok := readRewriteText(m.Desired, state, output)
		if !ok {
			return ErrSmartOutput
		}
		m.Desired = resolved
	}
	return nil
}
