package webapi

import (
	"log/slog"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

// OpenPollingAssistantEngine connects the existing QA receiver to the same
// authorized channel retrieval and durable billing as the hosted webhook.
// This reader opens no HTTP listener and runs no independent index worker.
func OpenPollingAssistantEngine(cfg *config.Config, pdb *database.PlatformDB, api *tg.DirectBotAPI, log *slog.Logger) (botingress.AssistantEngine, func(), error) {
	const dialect = database.DialectMySQL
	archive := knowledgearchive.NewStore(pdb.Scoped(), dialect)
	index, err := OpenArchiveIndex(cfg, pdb, archive, nil)
	if err != nil {
		return nil, nil, err
	}
	bill := billing.NewService(pdb, dialect)
	server := &Server{
		deps: Deps{
			Config: cfg, KnowledgeArchive: archive, DirectBotAPI: api, DB: &db.Manager{DB: pdb.Raw()},
			ChannelIndex: channelindex.New(pdb, dialect), WikiReader: wiki.NewHostedPublicReader(pdb.Raw()), WikiSpaces: wikispaces.New(pdb, dialect, bill),
		},
		logger: log, privateIndex: index, billingSvc: bill,
		byokStore: billing.NewBYOKStore(pdb.Scoped(), resolveBYOKKeyRing(cfg, netpolicy.DeployModeSaaS), netpolicy.DeployModeSaaS),
	}
	return server, server.ClosePrivateKnowledge, nil
}
