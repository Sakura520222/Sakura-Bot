import type { RouteRecordRaw } from "vue-router";
import { wikiRoutes } from "./wiki-routes.ts";

const loadAppLayout = () => import("../components/AppLayout.vue");

export const appRoutes: RouteRecordRaw[] = [
  wikiRoutes,
  {path:"/w-auth",name:"WikiDomainAuthorize",component:()=>import("../views/wiki/WikiDomainAuthorize.vue"),meta:{public:true}},
  {path:"/_wiki/receive",name:"WikiDomainReceive",component:()=>import("../views/wiki/WikiDomainReceive.vue"),meta:{public:true}},
  { path: "/w/:spaceSlug", name: "PublicSpace", component: () => import("../views/wiki/PublicSpaceView.vue"), meta: { public: true } },
  { path: "/w/:spaceSlug/pages/:pageSlug", name: "PublicSpaceArticle", component: () => import("../views/wiki/PublicSpaceView.vue"), meta: { public: true } },
  {
    path: "/login",
    name: "Login",
    component: () => import("../views/LoginView.vue"),
    meta: { public: true },
  },
  {
    path: "/",
    component: loadAppLayout,
    children: [
      // 一、总览（Overview）
      {
        path: "",
        name: "Dashboard",
        component: () => import("../views/DashboardView.vue"),
      },
      {
        path: "stats",
        name: "Stats",
        component: () => import("../views/StatsPage.vue"),
      },

      { path: "knowledge/spaces", name: "WikiSpaces", component: () => import("../views/wiki/SpaceWorkbench.vue") },

      // 二、社区资产（Communities & Chats：统一收敛原 Channels + BotChats）
      {
        path: "communities",
        name: "Communities",
        component: () => import("../views/CommunitiesView.vue"),
      },
      {
        path: "members",
        name: "Members",
        component: () => import("../views/MembersView.vue"),
      },
      {
        path: "channels",
        redirect: "/communities",
      },
      {
        path: "bot-chats",
        redirect: { path: "/communities", query: { tab: "bot-chats" } },
      },

      // 三、安全中心（Security · Sakura Guard：拆分为三专注子路由）
      {
        path: "security/queue",
        name: "SecurityQueue",
        component: () => import("../views/security/SecurityQueueView.vue"),
      },
      {
        path: "security/policies",
        name: "SecurityPolicies",
        component: () => import("../views/security/SecurityPoliciesView.vue"),
      },
      {
        path: "security/ai-learning",
        name: "SecurityAILearning",
        component: () => import("../views/security/SecurityAILearningView.vue"),
      },
      {
        path: "guard",
        redirect: "/security/queue",
      },

      // 四、内容与互动（Content & Engagement）
      {
        path: "schedules",
        name: "Schedules",
        component: () => import("../views/SchedulesView.vue"),
      },
      {
        path: "integrations",
        name: "Integrations",
        component: () => import("../views/IntegrationsView.vue"),
      },
      {
        path: "workflows",
        name: "Workflows",
        component: () => import("../views/automation/WorkflowsView.vue"),
      },
      {
        path: "forwarding",
        name: "Forwarding",
        component: () => import("../views/ForwardingPage.vue"),
      },
      {
        path: "publishing",
        name: "ScheduledPublications",
        component: () => import("../views/ScheduledPublicationsView.vue"),
      },
      {
        path: "submissions",
        name: "SubmissionReview",
        component: () => import("../views/SubmissionReviewView.vue"),
      },
      {
        path: "interaction",
        name: "Interaction",
        component: () => import("../views/InteractionView.vue"),
      },

      // 五、AI 与知识库（AI & Knowledge：P2 彻底拆解为 Models & Prompts + AI Assistant）
      {path:"automation/agents",name:"AgentRuntime",component:()=>import("../views/automation/AgentsView.vue")},
      {path:"ai/shared",name:"SharedKnowledge",component:()=>import("../views/ai/SharedKnowledgeView.vue")},
      {
        path: "ai/models",
        name: "ModelsAndPrompts",
        component: () => import("../views/ai/ModelsAndPromptsView.vue"),
      },
      {
        path: "ai/assistant",
        name: "AIAssistant",
        component: () => import("../views/ai/AIAssistantView.vue"),
      },
      {
        path: "ai-config",
        redirect: "/ai/models",
      },
      {
        path: "vector-store",
        name: "VectorStore",
        component: () => import("../views/VectorStoreView.vue"),
      },
      {
        path: "wiki/admin",
        name: "WikiAdmin",
        component: () => import("../views/wiki/WikiAdminView.vue"),
        meta: { public: false },
      },

      // 六、租户账号设置与商业化（Tenant Settings & Billing）
      { path: "team", name: "Team", component: () => import("../views/TeamView.vue") },
      {
        path: "userbot",
        name: "UserBot",
        component: () => import("../views/TelegramAccountsView.vue"),
      },
      {
        path: "billing",
        name: "Billing",
        component: () => import("../views/billing/BillingView.vue"),
      },

      {
        path: "system",
        redirect: "/admin/runtime",
      },
      {
        path: "commands",
        redirect: "/admin/commands",
      },
      {
        path: "database",
        redirect: "/",
      },
    ],
  },
  {
    path: "/admin",
    name: "PlatformAdmin",
    component: loadAppLayout,
    props: { platform: true },
    meta: { adminArea: true },
    children: [
      {
        path: "operations",
        name: "AdminOperations",
        component: () => import("../views/admin/OperationsView.vue"),
        meta: { platformAccess: "mappings" },
      },
      {
        path: "tenants",
        name: "AdminTenants",
        component: () => import("../views/billing/PlatformTenantsView.vue"),
        meta: { platformAccess: "owner" },
      },
      {
        path: "invites",
        name: "AdminInvites",
        component: () => import("../views/billing/PlatformInvitesView.vue"),
        meta: { platformAccess: "owner" },
      },
      {
        path: "pricing",
        name: "AdminPricing",
        component: () => import("../views/billing/PricingView.vue"),
        meta: { platformAccess: "owner" },
      },
      {
        path: "runtime",
        name: "AdminRuntime",
        component: () => import("../views/SystemView.vue"),
        meta: { platformAccess: "legacy-owner" },
      },
      {
        path: "break-glass",
        name: "BreakGlass",
        component: () => import("../views/admin/BreakGlassView.vue"),
        meta: { platformAccess: "support" },
      },
      {
        path: "telegram",
        name: "AdminTelegram",
        component: () => import("../views/admin/TelegramWebhookView.vue"),
        meta: { platformAccess: "owner" },
      },
      {
        path: "commands",
        name: "AdminCommands",
        component: () => import("../views/CommandsView.vue"),
        meta: { platformAccess: "legacy-owner" },
      },
      {
        path: "shared-knowledge",
        name: "SharedReview",
        component: () => import("../views/ai/SharedKnowledgeView.vue"),
        props: { admin: true },
        meta: { platformAccess: "owner" },
      },
    ],
  },
];
