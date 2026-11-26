package webapi

import (
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"log/slog"
)

// OpenPollingAssistantEngine connects the existing QA receiver to the same
// authorized channel retrieval and durable billing as the hosted webhook.
// This reader opens no HTTP listener and runs no independent index worker.
func OpenPollingAssistantEngine(cfg *config.Config, db *database.PlatformDB, api *tg.DirectBotAPI, log *slog.Logger) (botingress.AssistantEngine, func(), error) {
	const dialect = database.DialectMySQL
	archive := knowledgearchive.NewStore(db.Scoped(), dialect)
	index, err := OpenArchiveIndex(cfg, db, archive, nil)
	if err != nil {
		return nil, nil, err
	}
	server := &Server{deps: Deps{Config: cfg, KnowledgeArchive: archive, DirectBotAPI: api}, logger: log, privateIndex: index, billingSvc: billing.NewService(db, dialect),
		byokStore: billing.NewBYOKStore(db.Scoped(), resolveBYOKKeyRing(cfg, netpolicy.DeployModeSaaS), netpolicy.DeployModeSaaS)}
	return server, server.ClosePrivateKnowledge, nil
}
