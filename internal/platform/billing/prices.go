package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

var (
	ErrUnpricedModel     = errors.New("平台模型暂无有效价格")
	ErrPriceConflict     = errors.New("该价格保存请求已登记，提交内容不一致")
	ErrPricePrecondition = errors.New("模型报价已更新，请刷新后重试")
	ErrInvalidPrice      = errors.New("模型或计价参数无效")
)

const priceColumns = `provider, model, price_version, input_micros_per_1m, output_micros_per_1m,
	cache_read_micros_per_1m, cache_write_micros_per_1m, reasoning_micros_per_1m,
	min_reserve_micros, context_window`
const selectPrice = "SELECT " + priceColumns + " FROM model_prices"

// Upstream identifiers are case-sensitive, including on installations where
// the existing model_prices table sorts text with a case-insensitive collation.
func (s *Service) priceModelKey() string {
	if s.dialect == database.DialectMySQL {
		return "CAST(model AS BINARY)"
	}
	return "model"
}

func (p *ModelPrice) scanColumns() []any {
	return []any{&p.Provider, &p.Model, &p.PriceVersion, &p.InputMicrosPer1M, &p.OutputMicrosPer1M, &p.CacheReadMicrosPer1M, &p.CacheWriteMicrosPer1M, &p.ReasoningMicrosPer1M, &p.MinReserveMicros, &p.ContextWindow}
}

func readPrice(row interface{ Scan(...any) error }) (ModelPrice, error) {
	var p ModelPrice
	err := row.Scan(p.scanColumns()...)
	return p, err
}

func (s *Service) ActiveModelPrice(ctx context.Context, provider, model string) (ModelPrice, error) {
	p, err := readPrice(s.platform.Raw().QueryRowContext(ctx, selectPrice+" WHERE provider = ? AND "+s.priceModelKey()+` = ? AND active = TRUE ORDER BY created_at DESC, id DESC LIMIT 1`, provider, model))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrUnpricedModel
	}
	return p, err
}

// PublishedModelPrices exposes only platform pricing metadata to the operations console.
func (s *Service) PublishedModelPrices(ctx context.Context) ([]ModelPrice, error) {
	rows, err := s.platform.Raw().QueryContext(ctx, "SELECT "+priceColumns+" FROM (SELECT "+priceColumns+",ROW_NUMBER() OVER (PARTITION BY provider,"+s.priceModelKey()+` ORDER BY created_at DESC,id DESC) AS latest
		FROM model_prices WHERE provider='platform' AND active=TRUE) current_prices WHERE latest=1 ORDER BY model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]ModelPrice, 0)
	for rows.Next() {
		item, err := readPrice(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// PublishModelPrice appends an immutable snapshot. Replaying a previously published
// version cannot replace prices or move that version ahead of newer ones.
func (s *Service) PublishModelPrice(ctx context.Context, p ModelPrice) error {
	if !validPriceTerms(p) || strings.TrimSpace(p.PriceVersion) == "" || len(p.PriceVersion) > 32 {
		return ErrInvalidPrice
	}
	conflict := " ON DUPLICATE KEY UPDATE id=id"
	if s.dialect == database.DialectSQLite {
		conflict = " ON CONFLICT(provider, model, price_version) DO NOTHING"
	}
	_, err := s.platform.Raw().ExecContext(ctx, `INSERT INTO model_prices
		(id, provider, model, price_version, input_micros_per_1m, output_micros_per_1m, cache_read_micros_per_1m,
		 cache_write_micros_per_1m, reasoning_micros_per_1m, min_reserve_micros, context_window, active, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, TRUE, ?)`+conflict,
		database.NewUUIDv7Hex(), p.Provider, p.Model, p.PriceVersion, p.InputMicrosPer1M, p.OutputMicrosPer1M,
		p.CacheReadMicrosPer1M, p.CacheWriteMicrosPer1M, p.ReasoningMicrosPer1M, p.MinReserveMicros, p.ContextWindow,
		s.nowFn().Format("2006-01-02 15:04:05.000000"))
	if err != nil {
		return err
	}
	stored, err := readPrice(s.platform.Raw().QueryRowContext(ctx, selectPrice+" WHERE provider = ? AND model = ? AND price_version = ?", p.Provider, p.Model, p.PriceVersion))
	if err == nil && p != stored {
		return ErrPriceConflict
	}
	return err
}
func validPriceTerms(p ModelPrice) bool {
	return strings.TrimSpace(p.Provider) != "" && len(p.Provider) <= 64 && strings.TrimSpace(p.Model) != "" && len(p.Model) <= 128 &&
		p.InputMicrosPer1M >= 0 && p.OutputMicrosPer1M >= 0 && p.CacheReadMicrosPer1M >= 0 && p.CacheWriteMicrosPer1M >= 0 && p.ReasoningMicrosPer1M >= 0 &&
		p.MinReserveMicros > 0 && p.ContextWindow >= 0 && p.ContextWindow <= 2147483647
}

type PriceSaveOptions struct {
	RequestKey string
	// Expected, when present, is the previously observed opaque quote. An empty
	// value means the caller saw an unpriced model (HTTP If-None-Match: *).
	Expected        *string
	RequireExisting bool
}

func samePrice(a, b ModelPrice) bool {
	a.PriceVersion = ""
	b.PriceVersion = ""
	return a == b
}

// SaveModelPrice serializes publications for a single model on every replica.
// A fresh request key applied to an unchanged model records a replay receipt
// pointing to the existing quote, so it cannot invalidate tenant authorizations.
func (s *Service) SaveModelPrice(ctx context.Context, p ModelPrice, opts PriceSaveOptions) (ModelPrice, error) {
	p.PriceVersion = ""
	if !validPriceTerms(p) || len(opts.RequestKey) > 128 {
		return ModelPrice{}, ErrInvalidPrice
	}
	unlock := s.lockIfSQLite()
	defer unlock()
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return ModelPrice{}, err
	}
	defer tx.Rollback()
	// This writer lock also exists before the first price of a model. Admission
	// and historical settlement only read model_prices and never take this lock.
	lockSQL := " ON DUPLICATE KEY UPDATE save_key=save_key"
	if s.dialect == database.DialectSQLite {
		lockSQL = " ON CONFLICT(provider,model,save_key) DO UPDATE SET save_key=excluded.save_key"
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO model_price_saves(provider,model,save_key,snapshot_id) VALUES(?,?,'',NULL)`+lockSQL, p.Provider, p.Model); err != nil {
		return ModelPrice{}, err
	}
	key := ""
	if opts.RequestKey != "" {
		hash := sha256.Sum256([]byte(opts.RequestKey))
		key = hex.EncodeToString(hash[:])
		prior, err := readPrice(tx.QueryRowContext(ctx, selectPrice+` WHERE id=(SELECT snapshot_id FROM model_price_saves WHERE provider=? AND model=? AND save_key=?)`, p.Provider, p.Model, key))
		if err == nil {
			if !samePrice(prior, p) {
				return ModelPrice{}, ErrPriceConflict
			}
			return prior, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return ModelPrice{}, err
		}
	}
	var current ModelPrice
	var currentID, stamp string
	err = tx.QueryRowContext(ctx, "SELECT "+priceColumns+",id,CAST(created_at AS CHAR) FROM model_prices WHERE provider=? AND "+s.priceModelKey()+"=? AND active=TRUE ORDER BY created_at DESC,id DESC LIMIT 1", p.Provider, p.Model).Scan(append(current.scanColumns(), &currentID, &stamp)...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ModelPrice{}, err
	}
	if opts.RequireExisting && currentID == "" || opts.Expected != nil && current.PriceVersion != *opts.Expected {
		return ModelPrice{}, ErrPricePrecondition
	}
	if currentID == "" || !samePrice(p, current) {
		created := s.nowFn().UTC().Truncate(time.Microsecond)
		if stamp != "" {
			previous, ok := parseDBTime(stamp)
			if !ok {
				return ModelPrice{}, ErrInvalidPrice
			}
			if !created.After(previous) {
				created = previous.Add(time.Microsecond)
			}
		}
		currentID = database.NewUUIDv7Hex()
		p.PriceVersion = currentID
		_, err = tx.ExecContext(ctx, `INSERT INTO model_prices(id,provider,model,price_version,input_micros_per_1m,output_micros_per_1m,cache_read_micros_per_1m,
  cache_write_micros_per_1m,reasoning_micros_per_1m,min_reserve_micros,context_window,active,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,TRUE,?)`,
			currentID, p.Provider, p.Model, p.PriceVersion, p.InputMicrosPer1M, p.OutputMicrosPer1M, p.CacheReadMicrosPer1M, p.CacheWriteMicrosPer1M, p.ReasoningMicrosPer1M, p.MinReserveMicros, p.ContextWindow, created.Format(callTimeLayout))
		if err != nil {
			return ModelPrice{}, err
		}
		current = p
	}
	if key != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO model_price_saves(provider,model,save_key,snapshot_id) VALUES(?,?,?,?)`, p.Provider, p.Model, key, currentID); err != nil {
			return ModelPrice{}, err
		}
	}
	return current, tx.Commit()
}
