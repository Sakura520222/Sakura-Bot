package billing

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

var (
	ErrUnpricedModel = errors.New("平台模型暂无有效价格")
	ErrPriceConflict = errors.New("该价格版本已发布且内容不同")
	ErrInvalidPrice  = errors.New("模型单价或版本无效")
)

const selectPrice = `SELECT provider, model, price_version, input_micros_per_1m, output_micros_per_1m,
	cache_read_micros_per_1m, cache_write_micros_per_1m, reasoning_micros_per_1m,
	min_reserve_micros, context_window FROM model_prices`

func readPrice(row interface{ Scan(...any) error }) (ModelPrice, error) {
	var p ModelPrice
	err := row.Scan(&p.Provider, &p.Model, &p.PriceVersion, &p.InputMicrosPer1M, &p.OutputMicrosPer1M,
		&p.CacheReadMicrosPer1M, &p.CacheWriteMicrosPer1M, &p.ReasoningMicrosPer1M, &p.MinReserveMicros, &p.ContextWindow)
	return p, err
}

func (s *Service) ActiveModelPrice(ctx context.Context, provider, model string) (ModelPrice, error) {
	p, err := readPrice(s.platform.Raw().QueryRowContext(ctx, selectPrice+` WHERE provider = ? AND model = ? AND active = TRUE ORDER BY created_at DESC, id DESC LIMIT 1`, provider, model))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrUnpricedModel
	}
	return p, err
}

// PublishedModelPrices exposes only platform pricing metadata to the operations console.
func (s *Service) PublishedModelPrices(ctx context.Context) ([]ModelPrice, error) {
	rows, err := s.platform.Raw().QueryContext(ctx, selectPrice+` WHERE provider = 'platform' AND active = TRUE ORDER BY created_at DESC, id DESC LIMIT 50`)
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
	if strings.TrimSpace(p.Provider) == "" || len(p.Provider) > 64 || strings.TrimSpace(p.Model) == "" || len(p.Model) > 128 ||
		strings.TrimSpace(p.PriceVersion) == "" || len(p.PriceVersion) > 32 || p.InputMicrosPer1M < 0 || p.OutputMicrosPer1M < 0 ||
		p.CacheReadMicrosPer1M < 0 || p.CacheWriteMicrosPer1M < 0 || p.ReasoningMicrosPer1M < 0 ||
		p.MinReserveMicros <= 0 || p.ContextWindow < 0 || p.ContextWindow > 2147483647 {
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
