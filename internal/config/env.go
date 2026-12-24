// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package config

import (
	"os"
	"strconv"
	"strings"
	"sync/atomic"
)

// QA 进程消费的全部环境键（清单来源：行为规格 §4，逐项对齐 core/settings.py
// 与 qa_bot.py 的取值点）。QA_BOT_RUNTIME/QA_BOT_BINARY 为主进程侧开关键，
// 一并声明避免常量散落。
const (
	// 令牌与开关。
	KeyQABotToken       = "QA_BOT_TOKEN"
	KeyQABotEnabled     = "QA_BOT_ENABLED"
	KeyQABotUsername    = "QA_BOT_USERNAME"
	KeyTelegramAPIID    = "TELEGRAM_API_ID"
	KeyTelegramAPIHash  = "TELEGRAM_API_HASH"
	KeyTelegramBotToken = "TELEGRAM_BOT_TOKEN"

	// UserBot。
	KeyUserBotEnabled       = "USERBOT_ENABLED"
	KeyUserBotPhoneNumber   = "USERBOT_PHONE_NUMBER"
	KeyUserBotSessionPath   = "USERBOT_SESSION_PATH"
	KeyUserBotFallbackToBot = "USERBOT_FALLBACK_TO_BOT"

	// 组件日志（常量本体在 internal/logging 声明，这里列出供查阅：
	// SAKURA_LOG_COMPONENT / SAKURA_COMPONENT_LOG_FILE / LOG_LEVEL /
	// LOG_TO_FILE / LOG_FILE_PATH / LOG_FILE_MAX_SIZE /
	// LOG_FILE_BACKUP_COUNT / LOG_TO_CONSOLE / LOG_COLORIZE）。

	// MySQL。
	KeyMySQLHost            = "MYSQL_HOST"
	KeyMySQLPort            = "MYSQL_PORT"
	KeyMySQLUser            = "MYSQL_USER"
	KeyMySQLPassword        = "MYSQL_PASSWORD"
	KeyMySQLDatabase        = "MYSQL_DATABASE"
	KeyMySQLCharset         = "MYSQL_CHARSET"
	KeyMySQLPoolSize        = "MYSQL_POOL_SIZE"
	KeyMySQLMaxOverflow     = "MYSQL_MAX_OVERFLOW"
	KeyMySQLQAPoolSize      = "MYSQL_QA_POOL_SIZE"
	KeyMySQLQAPoolIdle      = "MYSQL_QA_POOL_IDLE"
	KeyMySQLPoolTimeout     = "MYSQL_POOL_TIMEOUT"
	KeyMySQLConnMaxLifetime = "MYSQL_CONN_MAX_LIFETIME_SEC"
	KeyMySQLConnMaxIdleTime = "MYSQL_CONN_MAX_IDLE_SEC"

	// 3.0 部署模式与安全边界。
	KeyDeployMode            = "SAKURA_DEPLOY_MODE" // self_hosted | saas
	KeyMultiReplica          = "SAKURA_MULTI_REPLICA"
	KeyTrustedProxies        = "TRUSTED_PROXIES"
	KeyAllowedOrigins        = "ALLOWED_ORIGINS"
	KeySessionSigningKey     = "SESSION_SIGNING_KEY"
	KeyMasterKEK             = "SAKURA_MASTER_KEK"
	KeyLegacyAdminAuth       = "SAKURA_LEGACY_ADMIN_AUTH"
	KeyAllowLegacyQueryToken = "ALLOW_LEGACY_QUERY_TOKEN"
	KeyInternalServiceSecret = "INTERNAL_SERVICE_SECRET"
	KeyTelegramWebhookSecret = "TELEGRAM_WEBHOOK_SECRET"
	KeyWikiAssistantURL      = "WIKI_ASSISTANT_URL"
	KeyWikiAssistantBind     = "WIKI_ASSISTANT_BIND"
	KeyWikiResearchURL       = "WIKI_RESEARCH_URL"
	KeyQABotExecMode         = "QA_BOT_EXEC_MODE" // subprocess | external
	KeyQABotWorkers          = "QA_BOT_WORKERS"

	// LLM（LLM_API_KEY 缺失时回退 DEEPSEEK_API_KEY）。
	KeyLLMAPIKey      = "LLM_API_KEY"
	KeyDeepseekAPIKey = "DEEPSEEK_API_KEY"
	KeyLLMBaseURL     = "LLM_BASE_URL"
	KeyLLMModel       = "LLM_MODEL"

	// 向量与嵌入与归档目录。
	KeyVectorDBPath         = "VECTOR_DB_PATH"
	KeyEmbeddingAPIKey      = "EMBEDDING_API_KEY"
	KeyEmbeddingAPIBase     = "EMBEDDING_API_BASE"
	KeyEmbeddingModel       = "EMBEDDING_MODEL"
	KeyEmbeddingDimension   = "EMBEDDING_DIMENSION"
	KeyQdrantURL            = "QDRANT_URL"
	KeyChannelIndexURL      = "SAKURA_CHANNEL_INDEX_URL"
	KeyChannelIndexPrefix   = "SAKURA_CHANNEL_INDEX_PREFIX"
	KeyChannelIndexUsername = "SAKURA_CHANNEL_INDEX_USERNAME"
	KeyChannelIndexPassword = "SAKURA_CHANNEL_INDEX_PASSWORD"
	KeyQdrantAPIKey         = "QDRANT_API_KEY"
	KeyMessageSourceDir     = "MESSAGE_SOURCE_DIR"
	KeySummaryAuditDir      = "SUMMARY_AUDIT_DIR"

	// 总结与调度与投票。
	KeySummaryContextTokens   = "SUMMARY_CONTEXT_TOKENS"
	KeySummaryOutputTokens    = "SUMMARY_OUTPUT_TOKENS"
	KeyEnablePoll             = "ENABLE_POLL"
	KeyPollRegenThreshold     = "POLL_REGEN_THRESHOLD"
	KeyEnableVoteRegenRequest = "ENABLE_VOTE_REGEN_REQUEST"
	KeyPollPublicVoters       = "POLL_PUBLIC_VOTERS"
	KeySchedulerTimezone      = "SCHEDULER_TIMEZONE"
	KeyTZ                     = "TZ"

	// WebUI。
	KeyWebUIEnabled = "WEBUI_ENABLED"
	KeyWebUIHost    = "WEBUI_HOST"
	KeyWebUIPort    = "WEBUI_PORT"
	KeyWebUIDevMode = "WEBUI_DEV_MODE"

	// Wiki 登录与助手。
	KeyWikiLoginEnabled            = "WIKI_LOGIN_ENABLED"
	KeyWikiLoginOrigin             = "WIKI_LOGIN_ORIGIN"
	KeyWikiTelegramClientSecret    = "WIKI_TELEGRAM_CLIENT_SECRET"
	KeyWikiAssistantEnabled        = "WIKI_ASSISTANT_ENABLED"
	KeyWikiAssistantCheckinEnabled = "WIKI_ASSISTANT_CHECKIN_ENABLED"
	KeyWikiAssistantPort           = "WIKI_ASSISTANT_PORT"

	// 重排。
	KeyRerankerAPIKey  = "RERANKER_API_KEY"
	KeyRerankerAPIBase = "RERANKER_API_BASE"
	KeyRerankerModel   = "RERANKER_MODEL"
	KeyRerankerTopK    = "RERANKER_TOP_K"
	KeyRerankerFinal   = "RERANKER_FINAL"

	// 配额与管理员。
	KeyQABotUserLimit  = "QA_BOT_USER_LIMIT"
	KeyQABotDailyLimit = "QA_BOT_DAILY_LIMIT"
	KeyReportAdminIDs  = "REPORT_ADMIN_IDS"

	// 频道 / 语言 / 人格。
	KeyTargetChannel = "TARGET_CHANNEL"
	KeyLanguage      = "LANGUAGE"
	KeyQABotPersona  = "QA_BOT_PERSONA"

	// 主进程侧运行时开关（QA 进程自身不消费）。
	KeyQABotRuntime = "QA_BOT_RUNTIME"
	KeyQABotBinary  = "QA_BOT_BINARY"

	// Go 运行时内存上限（README 硬规则 5：默认 96MiB，env 可调）。
	KeyGoMemLimit = "GOMEMLIMIT"
)

// Env 是不可变的进程环境 + data/.env 覆盖快照。
// .env 值覆盖进程环境（对齐 settings.py:34 的 override=True）。
type Env struct {
	values     map[string]string
	deployment atomic.Pointer[deploymentEnvironment]
	merchant   atomic.Pointer[deploymentEnvironment]
}

// NewEnv 构建环境快照：先拷贝进程环境，再解析 dataEnvPath（存在时）覆盖同名键。
func NewEnv(dataEnvPath string) *Env {
	values := make(map[string]string, 64)
	for _, kv := range os.Environ() {
		if k, v, ok := splitEnv(kv); ok {
			values[k] = v
		}
	}
	if dataEnvPath != "" {
		if content, err := os.ReadFile(dataEnvPath); err == nil {
			for k, v := range ParseDotEnv(string(content)) {
				values[k] = v
			}
		}
		// 文件缺失/不可读：对齐 python-dotenv 宽松行为，直接退回进程环境。
	}
	return &Env{values: values}
}

// newEnvFromMap 以给定键值构建快照（测试与装配用）。
func newEnvFromMap(values map[string]string) *Env {
	copied := make(map[string]string, len(values))
	for k, v := range values {
		copied[k] = v
	}
	return &Env{values: copied}
}

// splitEnv 按“第一个 =”切分 KEY=VALUE。
func splitEnv(kv string) (string, string, bool) {
	idx := strings.IndexByte(kv, '=')
	if idx <= 0 {
		return "", "", false
	}
	return kv[:idx], kv[idx+1:], true
}

// ParseDotEnv 手写解析器（设计 §3.1，对齐 python-dotenv 宽松行为）：
//   - 仅整行注释：# 开头（允许前导空白）跳过；
//   - 可选 export 前缀；
//   - KEY=VALUE 按“第一个 =”切分，键值两侧空白剔除；
//   - 成对单/双引号剥离；
//   - 无 = 或空键的坏行跳过。
func ParseDotEnv(content string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue // 坏行跳过
		}
		key := strings.TrimSpace(line[:idx])
		if key == "" {
			continue
		}
		value := strings.TrimSpace(line[idx+1:])
		value = stripPairedQuotes(value)
		out[key] = value
	}
	return out
}

// stripPairedQuotes 剥离成对的单/双引号（各一层）。
func stripPairedQuotes(v string) string {
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

// Lookup 返回键值与是否存在；快照内“存在但为空”会以 ("", true) 返回，
// 与 os.LookupEnv 语义一致（qa_bot.py:94 依赖该区分）。
func (e *Env) Lookup(key string) (string, bool) {
	if binding := e.merchant.Load(); binding != nil {
		if _, managed := merchantFields[key]; managed {
			v, ok := binding.applied[key]
			return v, ok
		}
	}
	if binding := e.deployment.Load(); binding != nil {
		if _, managed := deploymentFields[key]; managed {
			v, ok := binding.applied[key]
			return v, ok
		}
	}
	v, ok := e.values[key]
	return v, ok
}

// Get 等价 os.getenv(key)：不存在返回空串。
func (e *Env) Get(key string) string {
	v, _ := e.Lookup(key)
	return v
}

// GetDefault 等价 os.getenv(key, def)：仅当键不存在时用默认值。
func (e *Env) GetDefault(key, def string) string {
	if v, ok := e.Lookup(key); ok {
		return v
	}
	return def
}

// GetIntDef 解析整数；缺失或非法时返回默认值
// （对齐 qa_quota.py:26-28 的 int(os.getenv(...)) + ValueError → default）。
func (e *Env) GetIntDef(key string, def int64) int64 {
	if e == nil {
		return def
	}
	raw, ok := e.Lookup(key)
	if !ok {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return def
	}
	return n
}

// GetNativeIntDef parses an environment value for a Go int destination.
func (e *Env) GetNativeIntDef(key string, def int) int {
	if e == nil {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(e.Get(key)))
	if err != nil {
		return def
	}
	return n
}

// GetBoolDef 按 pydantic 宽松布尔语义解析（true/1/yes/on 与 false/0/no/off）；缺失或非法时返回 def。
func (e *Env) GetBoolDef(key string, def bool) bool {
	if e == nil {
		return def
	}
	raw, ok := e.Lookup(key)
	if !ok {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return def
	}
}
