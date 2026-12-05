// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/botcmd"
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/media"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/breakglass"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/integrations"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/lifecycle"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/publishing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikibuild"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
	"github.com/Sakura520222/Sakura-Bot/internal/poll"
	"github.com/Sakura520222/Sakura-Bot/internal/scheduler"
	"github.com/Sakura520222/Sakura-Bot/internal/summary"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/vectors"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

// Deps contains the services owned by the main Bot process.
type Deps struct {
	ChannelIndex              *channelindex.Store
	BusinessRoles             *rolegrants.Store
	WikiDomainLookup          func(context.Context, string) ([]string, error)
	WikiSpaces                *wikispaces.Store
	WikiBuilds                *wikibuild.Service
	BreakGlass                *breakglass.Store
	Cache                     *sharedcache.Store
	HostedAssistant           *botingress.Runtime
	RateGate                  sharedcache.Gate
	EdgeRelay                 *edgerelay.Store
	HostedUserBots            *userbotpool.Store
	OriginalUserBot           func() bool
	OriginalUserBotTelegramID func() int64
	TenantLifecycle           *lifecycle.Service
	Integrations              *integrations.Service
	WikiMediaStatus           func(context.Context) (wiki.MediaProgress, error)
	Workflows                 *automation.Store
	Agents                    *agentruntime.Store
	MediaAssets               *mediaassets.Store
	CustomBots                *botingress.CustomAccounts
	BindingBotIdentity        func(context.Context) (int64, string)
	AgentApprovalBotIdentity  func(context.Context) (int64, string)
	ControlPlane              bool
	Context                   context.Context
	Config                    *config.Config
	DB                        *db.Manager
	BotClient                 *mtproto.Client
	MainIndexHistory          MainIndexHistoryReader
	UserBot                   *mtproto.UserBotManager
	CommandRouter             *botcmd.Router
	Scheduler                 *scheduler.Scheduler
	SummaryService            *summary.Service
	TimeManager               *summary.TimeManager
	PollRegenerations         *poll.RegenStore
	Vector                    *vectors.Store
	Images                    *media.ImagePipeline
	Embedding                 *embedder.Generator
	HistoryClient             func() mtproto.Messenger
	Guard                     *guard.Service
	QAManager                 QAProcess
	LocalWikiAssistant        func() http.Handler
	TriggerRestart            func(reason string)
	StartedAt                 time.Time
	Wiki                      *wiki.Runtime
	WikiReader                *wiki.PublicReader
	WikiStore                 *wiki.Store
	WikiAccounts              *wiki.AccountService
	WikiAvatars               *wiki.AvatarService
	DirectBotAPI              *tg.DirectBotAPI
	UpstreamHTTP              *http.Client
	Identity                  *identity.Service
	TenantRepo                *tenantstore.Repository
	Onboarding                *tenantstore.OnboardingService
	KnowledgeArchive          *knowledgearchive.Store
	SharedKnowledge           *knowledgearchive.Sharing
	ManagedGuard              *managedguard.Store
	Distribution              *distribution.Store
	Publications              *publishing.Store
	SubmissionReviews         SubmissionPublisher
	CheckDistribution         func(context.Context, int64, int64) error
	PrivateKnowledge          *privateKnowledge
	ChatBindVerifier          tenantstore.ChatBindVerifier
	WebhookHandler            *botapi.WebhookHandler
	WebhookQueue              botapi.QueueOperations
	Billing                   *billing.Service
	Payments                  *billing.PaymentRouter
	BYOK                      *billing.BYOKStore
	ConsumeLegacyLoginReplay  func(context.Context, string, time.Time) (bool, error)
	Logger                    *slog.Logger
	StaticDir                 string

	CheckDistributionTarget    func(context.Context, int64) error
	CheckNativeCollectorTarget func(context.Context, int64, int64) error
	ResolveDistributionSource  func(context.Context, string) (distribution.ExternalSource, error)
}

type Server struct {
	publicSearchScopes publicChannelScopeCache
	wikiExchange       func(context.Context, wiki.LoginConfig, string, string, string) (*wiki.TelegramIdentity, error)
	ops                operationsStats
	edgeRL             *IPRateLimiter
	mediaIO            chan struct{}
	deps               Deps
	logger             *slog.Logger
	wikiLoginRL        *IPRateLimiter
	wikiPublicRL       *IPRateLimiter
	authLoginRL        *IPRateLimiter
	signupAttemptRL    *IPRateLimiter
	trustedProxies     *TrustedProxySet
	allowedOrigins     map[string]struct{}
	identitySvc        *identity.Service
	tenantRepo         *tenantstore.Repository
	onboardingSvc      *tenantstore.OnboardingService
	webhookHandler     *botapi.WebhookHandler
	billingSvc         *billing.Service
	paymentRouter      *billing.PaymentRouter
	byokStore          *billing.BYOKStore
	handler            http.Handler
	startedAt          time.Time
	summaryJobs        *summaryJobs
	privateIndex       *privateKnowledge
}

// New builds the handler for both the API and the Vue application.
func New(deps Deps) *Server {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.StartedAt.IsZero() {
		deps.StartedAt = time.Now()
	}
	if deps.Wiki != nil {
		deps.WikiReader = deps.Wiki.Reader
		deps.WikiStore = deps.Wiki.Store
		deps.WikiAccounts = deps.Wiki.Accounts
		deps.WikiAvatars = deps.Wiki.Avatar
	}
	if deps.WikiAccounts != nil && deps.ConsumeLegacyLoginReplay == nil {
		deps.ConsumeLegacyLoginReplay = deps.WikiAccounts.ConsumeLegacyReplay
	}
	var rawProxies, rawOrigins string
	if deps.Config != nil && deps.Config.Env != nil {
		rawProxies = deps.Config.Env.Get(config.KeyTrustedProxies)
		rawOrigins = deps.Config.Env.Get(config.KeyAllowedOrigins)
	}
	idSvc := deps.Identity
	tenantRepo := deps.TenantRepo
	onboardingSvc := deps.Onboarding
	billingSvc := deps.Billing
	paymentRouter := deps.Payments
	byokStore := deps.BYOK
	deployMode := netpolicy.DeployModeSelfHosted
	if deps.Config != nil && deps.Config.IsSaaSMode() {
		deployMode = netpolicy.DeployModeSaaS
	}
	if deps.DB != nil && deps.DB.DB != nil {
		if deps.ChannelIndex == nil {
			deps.ChannelIndex = channelindex.New(deps.DB.PlatformDB(), database.DialectMySQL)
		}
		if deps.BreakGlass == nil && deps.Config != nil && deps.Config.IsSaaSMode() {
			deps.BreakGlass = breakglass.New(deps.DB.PlatformDB(), database.DialectMySQL, nil)
		}
		if deps.ControlPlane && deps.Distribution == nil {
			deps.Distribution = distribution.New(deps.DB.PlatformDB(), database.DialectMySQL, billing.NewService(deps.DB.PlatformDB(), database.DialectMySQL).AdmitForwardingRule)
		}
		if deps.ControlPlane && deps.ManagedGuard == nil {
			deps.ManagedGuard = managedguard.New(deps.DB.ScopedDB(), database.DialectMySQL)
		}
		if idSvc == nil {
			idSvc = identity.NewService(deps.DB.PlatformDB(), database.DialectMySQL)
		}
		if tenantRepo == nil {
			tenantRepo = tenantstore.NewRepository(deps.DB.PlatformDB())
		}
		if billingSvc == nil {
			billingSvc = billing.NewService(deps.DB.PlatformDB(), database.DialectMySQL)
		}
		if deps.WikiSpaces == nil {
			deps.WikiSpaces = wikispaces.New(deps.DB.PlatformDB(), database.DialectMySQL, billingSvc)
		}
		if byokStore == nil {
			if kr := resolveBYOKKeyRing(deps.Config, deployMode); kr != nil {
				byokStore = billing.NewBYOKStore(deps.DB.ScopedDB(), kr, deployMode)
			}
		}
	}
	if deps.BusinessRoles == nil && deps.DB != nil && deps.DB.DB != nil && deployMode == netpolicy.DeployModeSaaS {
		deps.BusinessRoles = rolegrants.New(deps.DB.PlatformDB())
	}
	if deps.BusinessRoles != nil && deps.WikiSpaces != nil {
		deps.WikiSpaces = deps.WikiSpaces.WithBusinessRoles(deps.BusinessRoles)
	}
	if deps.WikiBuilds == nil && deps.DB != nil && deps.DB.DB != nil && deps.WikiSpaces != nil && billingSvc != nil && deployMode == netpolicy.DeployModeSaaS {
		deps.WikiBuilds = wikibuild.New(deps.DB.PlatformDB(), deps.WikiSpaces, billingSvc, byokStore, wikiBuildModels(deps.Config))
		if deps.Workflows != nil {
			deps.WikiBuilds.UseWorkflowSignals(deps.Workflows)
		}
	}
	if deployMode == netpolicy.DeployModeSaaS && onboardingSvc != nil {
		onboardingSvc = onboardingSvc.WithManagedChatAdmission(billingSvc.AdmitManagedChat)
	}
	if paymentRouter == nil && billingSvc != nil {
		paymentRouter = OpenPaymentRouter(deps.Config, billingSvc)
	}
	whHandler := deps.WebhookHandler
	if whHandler == nil && (deps.ControlPlane || deps.Config == nil || !deps.Config.InPlaceSaaS()) {
		cfg := deps.Config
		whHandler = botapi.NewWebhookHandler(func(_ context.Context, accountID string) (string, bool, error) {
			if cfg == nil {
				return "", false, nil
			}
			sec := cfg.TelegramWebhookSecret()
			if sec == "" || accountID != "main" {
				return "", false, nil
			}
			return sec, true, nil
		}, nil)
	}
	s := &Server{wikiExchange: wiki.ExchangeCode, edgeRL: NewIPRateLimiter(360, time.Minute, 4096), mediaIO: make(chan struct{}, 4),
		deps:            deps,
		logger:          deps.Logger,
		startedAt:       deps.StartedAt,
		wikiLoginRL:     NewIPRateLimiter(60, time.Minute, 4096),
		wikiPublicRL:    NewIPRateLimiter(120, time.Minute, 4096),
		authLoginRL:     NewIPRateLimiter(30, time.Minute, 4096),
		signupAttemptRL: NewIPRateLimiter(8, time.Minute, 4096),
		trustedProxies:  ParseTrustedProxies(rawProxies),
		allowedOrigins:  parseAllowedOrigins(rawOrigins),
		identitySvc:     idSvc,
		tenantRepo:      tenantRepo,
		onboardingSvc:   onboardingSvc,
		webhookHandler:  whHandler,
		billingSvc:      billingSvc,
		paymentRouter:   paymentRouter,
		byokStore:       byokStore,
	}
	if deps.Context != nil && deps.SummaryService != nil {
		s.summaryJobs = newSummaryJobs(deps.Context, deps.Logger, deps.SummaryService.GenerateChannelSummary)
	}
	if deps.PrivateKnowledge != nil {
		s.privateIndex = deps.PrivateKnowledge
	} else if deps.Config != nil && deps.Config.Env != nil && tenantRepo != nil {
		index, err := newPrivateKnowledge(deps.Config)
		if err != nil {
			s.logger.Warn("私有向量索引配置不可用", "error", err)
		}
		s.privateIndex = index
	}
	s.handler = s.wrapMiddlewares(s.routes())
	return s
}

// OpenPaymentRouter uses the same provider configuration for HTTP callbacks and financial workers.
func OpenPaymentRouter(cfg *config.Config, billingSvc *billing.Service) *billing.PaymentRouter {
	paymentRouter := billing.NewPaymentRouter(billingSvc)
	if cfg != nil && cfg.Env != nil {
		if cfg.IsSaaSMode() {
			if keys, err := runtimeconfig.KeyRing(cfg, true); err == nil {
				paymentRouter.UseRetiredPaymentKeys(keys)
			}
		}
		for envKey, provName := range map[string]string{
			"PAYMENT_WEBHOOK_SECRET_STRIPE": billing.PaymentProviderStripe,
			"PAYMENT_WEBHOOK_SECRET_PADDLE": billing.PaymentProviderPaddle,
			"PAYMENT_WEBHOOK_SECRET_STARS":  billing.PaymentProviderTelegramStars,
		} {
			if sec := strings.TrimSpace(cfg.Env.Get(envKey)); sec != "" {
				paymentRouter.Register(billing.NewHMACPaymentProvider(provName, sec))
			}
		}
		env := cfg.Env
		if env.Get("STRIPE_SECRET_KEY") != "" || env.Get("STRIPE_WEBHOOK_SECRET") != "" {
			native, err := billing.NewStripeCheckout(env.Get("STRIPE_SECRET_KEY"), env.Get("STRIPE_WEBHOOK_SECRET"), env.Get("STRIPE_RETURN_URL"))
			if err != nil {
				slog.Warn("Stripe Checkout 配置不完整", "error", err)
			} else {
				paymentRouter.Register(native.WithRelaySecret(env.Get("PAYMENT_WEBHOOK_SECRET_STRIPE")))
			}
		}
		if env.Get("PADDLE_API_KEY") != "" || env.Get("PADDLE_WEBHOOK_SECRET") != "" {
			native, err := billing.NewPaddleCheckout(billing.PaddleConfig{
				APIKey: env.Get("PADDLE_API_KEY"), WebhookSecret: env.Get("PADDLE_WEBHOOK_SECRET"),
				ProductID: env.Get("PADDLE_PRODUCT_ID"), CheckoutURL: env.Get("PADDLE_CHECKOUT_URL"),
				Environment: env.Get("PADDLE_ENVIRONMENT"), RelaySecret: env.Get("PAYMENT_WEBHOOK_SECRET_PADDLE"),
			})
			if err != nil {
				slog.Warn("Paddle Checkout 配置不完整", "error", err)
			} else {
				paymentRouter.Register(native)
			}
		}
		if cfg.IsSaaSMode() && (!cfg.InPlaceSaaS() || cfg.MainWebhookTransport()) && env.Get("TELEGRAM_WEBHOOK_SECRET") != "" {
			token, relay := cfg.TelegramBotToken(), env.Get("PAYMENT_WEBHOOK_SECRET_STARS")
			support := env.Get("TELEGRAM_STARS_SUPPORT_TEXT")
			receiver, err := billing.NewStarsReceiptReceiver(token, support, relay, nil)
			if err == nil {
				if prices := strings.TrimSpace(env.Get("TELEGRAM_STARS_PLAN_PRICES")); prices != "" {
					checkout, err := billing.NewStarsCheckout(token, prices, support, relay, nil)
					if err != nil {
						slog.Warn("Telegram Stars 配置不完整", "error", err)
					} else {
						receiver = checkout
					}
				}
				paymentRouter.Register(receiver)
			}
		}

	}
	return paymentRouter
}

// ClosePrivateKnowledge releases the vector index resources owned by this server.
func (s *Server) ClosePrivateKnowledge() {
	if s.privateIndex == nil {
		return
	}
	if store, ok := s.privateIndex.store.(interface{ Close() error }); ok {
		if err := store.Close(); err != nil {
			s.logger.Warn("关闭私有向量索引失败", "error", err)
		}
	}
}

// StopSummaryJobs cancels outstanding WebUI summaries and waits for the workers to exit.
func (s *Server) StopSummaryJobs() {
	if s.summaryJobs != nil {
		s.summaryJobs.stop()
	}
}

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", s.prometheus)
	s.registerV1Routes(mux)
	s.registerPublicNewsRoutes(mux)
	if s.deps.ControlPlane {
		mux.HandleFunc("GET /api/health", s.handleHealth)
		s.registerModelPoolRoutes(mux)
		if s.deps.Wiki != nil {
			s.registerOriginalWiki(mux)
		} else {
			mux.HandleFunc("GET /api/wiki/account/callback", s.wikiAccountCallback)
		}
		mux.HandleFunc("/", s.serveStatic)
		return mux
	}
	s.registerCoreRoutes(mux)
	s.registerDocsRoutes(mux)
	s.registerAIRoutes(mux)
	s.registerDatabaseRoutes(mux)
	s.registerForwardingRoutes(mux)
	s.registerOriginalWiki(mux)
	s.registerSystemRoutes(mux)
	s.registerStatsRoutes(mux)
	s.registerScheduleRoutes(mux)
	s.registerInteractionRoutes(mux)
	s.registerVectorRoutes(mux)
	s.registerImageRoutes(mux)
	s.registerGuardRoutes(mux)
	mux.HandleFunc("/", s.serveStatic)
	return mux
}

func (s *Server) registerOriginalWiki(mux *http.ServeMux) {
	s.registerPublicWikiRoutes(mux)
	s.registerWikiAccountRoutes(mux)
	s.registerWikiAssistantRoutes(mux)
	s.registerWikiCommunityRoutes(mux)
	s.registerWikiResearchRoutes(mux)
	s.registerWikiAdminRoutes(mux)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.ops.active.Add(1)
	defer func() {
		elapsed := time.Since(start)
		s.ops.active.Add(-1)
		s.ops.total.Add(1)
		s.ops.duration.Add(uint64(elapsed))
		s.ops.observeHTTP(r.URL.Path, elapsed)
	}()
	s.handler.ServeHTTP(w, r)
}

func (s *Server) botToken() string {
	if s.deps.Config == nil || s.deps.Config.Env == nil {
		return ""
	}
	return s.deps.Config.TelegramBotToken()
}

func (s *Server) devMode() bool {
	return s.legacyAdminSessionsEnabled() && s.deps.Config != nil && s.deps.Config.Env != nil && s.deps.Config.WebUIDevMode()
}

var viteAssetName = regexp.MustCompile(`^assets/[^/]+-[A-Za-z0-9_-]{8}\.(?:css|js)$`)

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		writeHTTPError(w, http.StatusNotFound, "Not Found")
		return
	}
	if s.deps.StaticDir == "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(s.deps.StaticDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name != "" && filepath.Ext(name) != "" {
		if file, err := root.Open(name); err == nil {
			defer file.Close()
			if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
				if viteAssetName.MatchString(name) {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				http.ServeContent(w, r, info.Name(), info.ModTime(), file)
				return
			}
		}
		if strings.HasPrefix(name, "assets/") {
			http.NotFound(w, r)
			return
		}
	}
	index, err := root.Open("index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer index.Close()
	info, err := index.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "index.html", info.ModTime(), index)
}

// resolveBYOKKeyRing selects the deployment's stable envelope key.
func resolveBYOKKeyRing(cfg *config.Config, mode netpolicy.DeployMode) *crypto.KeyRing {
	ring, err := runtimeconfig.KeyRing(cfg, mode == netpolicy.DeployModeSaaS)
	if err != nil {
		return nil
	}
	return ring
}
