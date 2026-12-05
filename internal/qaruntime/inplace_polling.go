package qaruntime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"github.com/go-telegram/bot/models"
)

type qaFetch func(context.Context, int64) ([]json.RawMessage, error)
type qaTenantRoute func(context.Context, json.RawMessage) (bool, error)
type qaAccount struct {
	runtime *botingress.Runtime
	fetch   qaFetch
	close   func()
}

func registerSharedWebhook(ctx context.Context, cfg *config.Config, api *tg.DirectBotAPI) error {
	if err := cfg.ValidateQATransport(); err != nil {
		return err
	}
	if !cfg.QAUsesWebhook() {
		return botingress.ErrQATransport
	}
	manager := db.New(cfg)
	if err := manager.Open(ctx); err != nil {
		return errors.New("QA registration could not connect to its database")
	}
	defer manager.Close()
	receiver, err := botingress.NewQAWebhookAssistant(cfg, manager.PlatformDB(), database.DialectMySQL, api, slog.Default())
	if err != nil {
		return err
	}
	return receiver.RegisterSharedQA(ctx, cfg.Env.Get("ASSISTANT_WEBHOOK_PUBLIC_URL"), allUpdateTypes)
}

func openSharedQA(cfg *config.Config, db *database.PlatformDB, cache *sharedcache.Store, api *tg.DirectBotAPI, log *slog.Logger) (*qaAccount, error) {
	build := botingress.NewPollingAssistant
	if cfg.QAUsesWebhook() {
		build = botingress.NewQAWebhookAssistant
	}
	rt, err := build(cfg, db, database.DialectMySQL, api, log)
	if err != nil {
		return nil, err
	}
	engine, closeEngine, err := webapi.OpenPollingAssistantEngine(cfg, db, api, log)
	if err != nil {
		return nil, err
	}
	rt.UseAssistantEngine(engine)
	webapi.ConfigureHostedAssistantPublicAI(rt, engine)
	webapi.ConfigureHostedAssistantIndex(cfg, db, rt, engine, log)
	rt.UseRedis(cache.Client())
	if cfg.QAUsesWebhook() {
		return &qaAccount{runtime: rt, close: closeEngine}, nil
	}
	token := cfg.QABotToken()
	pollAPI := tg.NewDirectBotAPI(tg.WithDirectTimeout(35 * time.Second)).ForAccount(opmetrics.Assistant)
	return &qaAccount{runtime: rt, close: closeEngine, fetch: func(ctx context.Context, offset int64) ([]json.RawMessage, error) {
		var batch []json.RawMessage
		err := pollAPI.CallMethod(ctx, token, "getUpdates", map[string]any{"offset": offset, "timeout": 25, "limit": 20, "allowed_updates": allUpdateTypes}, &batch)
		return batch, err
	}}, nil
}

func (p *qaAccount) run(ctx context.Context, legacy func(context.Context, *models.Update), log *slog.Logger) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := p.runtime.RunPollingAssistant(ctx); err != nil && ctx.Err() == nil {
			log.Error("QA 租户队列停止", "error", err)
		}
	}()
	pollQA(ctx, p.fetch, p.runtime.RoutePollingAssistant, legacy, log)
	<-done
}

// Telegram confirms a batch when it receives a greater getUpdates offset.
// Advance only after a durable tenant receipt or the synchronous legacy dispatch.
// On transient storage failure the outstanding update stays on Telegram.
func pollQA(ctx context.Context, fetch qaFetch, route qaTenantRoute, legacy func(context.Context, *models.Update), log *slog.Logger) {
	var offset int64
	delay := time.Second
	for ctx.Err() == nil {
		batch, err := fetch(ctx, offset)
		if err == nil {
			if len(batch) == 0 {
				offset = 0
			} // The previous offset has been acknowledged.
			for _, raw := range batch {
				var header struct {
					ID int64 `json:"update_id"`
				}
				if json.Unmarshal(raw, &header) != nil || header.ID <= 0 {
					err = botapi.ErrInvalidUpdate
					break
				}
				if header.ID < offset {
					continue
				}
				handled, routeErr := route(ctx, raw)
				if routeErr != nil && !errors.Is(routeErr, botapi.ErrInvalidUpdate) {
					err = routeErr
					break
				}
				if routeErr == nil && !handled {
					var upd models.Update
					if decodeErr := json.Unmarshal(raw, &upd); decodeErr == nil {
						legacy(ctx, &upd)
					} else {
						log.Warn("QA 略过无法解析的旧版更新", "update_id", header.ID)
					}
				}
				offset = header.ID + 1
			}
		}
		if err == nil {
			delay = time.Second
			continue
		}
		if ctx.Err() != nil {
			return
		}
		wait := delay
		var flood *tg.RetryAfterError
		if errors.As(err, &flood) && flood.RetryAfter > 0 {
			wait = max(wait, time.Duration(flood.RetryAfter*float64(time.Second)))
		}
		log.Warn("QA 长轮询或租户入队暂缓", "retry_after", wait)
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		delay = min(30*time.Second, delay*2)
	}
}

func checkPollingWebhook(ctx context.Context, api *tg.DirectBotAPI, token string) error {
	var info struct {
		URL string `json:"url"`
	}
	if err := api.CallMethod(ctx, token, "getWebhookInfo", map[string]any{}, &info); err != nil {
		return errors.New("unable to confirm the existing QA receiver with getWebhookInfo")
	}
	if info.URL != "" {
		return errors.New("QA Bot already has a Telegram webhook; select webhook mode or remove the webhook explicitly before polling")
	}
	return nil
}
