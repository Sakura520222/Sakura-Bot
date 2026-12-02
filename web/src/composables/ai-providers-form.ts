import type { AIProvider, AIProvidersConfig, AIProvidersInput, AIProviderRoute, AIPurpose, AIServicesConfig, AIVisionSettings } from "../api/modules";
import { aiPurposes } from "./ai-profiles-form.ts";

export interface AIProviderDraft extends AIProvider { api_key: string; clear_api_key: boolean }
export interface AIProvidersDraft {
  providers: Record<string, AIProviderDraft>;
  routing: Record<AIPurpose, AIProviderRoute>;
  vision: AIVisionSettings;
  revision: string;
  services?: AIServicesConfig;
}

/** getRandomValues also works on HTTP deployments where randomUUID is unavailable. */
export function createProviderId(): string {
  const bytes = globalThis.crypto.getRandomValues(new Uint8Array(16));
  return `provider_${Array.from(bytes, byte => byte.toString(16).padStart(2, "0")).join("")}`;
}

export function createProvidersDraft(config: AIProvidersConfig): AIProvidersDraft {
  return {
    providers: Object.fromEntries(Object.entries(config.providers).map(([id, provider]) => [id, {
      ...provider, api_key: "", clear_api_key: false,
      models: Object.fromEntries(Object.entries(provider.models).map(([key, model]) => [key, { ...model }])),
    }])),
    routing: Object.fromEntries(aiPurposes.map(({ key }) => [key, { provider_id: "", model_id: "", ...config.routing[key] }])) as Record<AIPurpose, AIProviderRoute>,
    vision: { ...config.vision }, revision: config.revision,
    ...(config.services ? { services: {
      default: { ...config.services.default },
      embedding: { ...config.services.embedding },
      reranking: { ...config.services.reranking },
    } } : {}),
  };
}
export function providersPayload(draft: AIProvidersDraft): AIProvidersInput {
  return {
    version: 2,
    providers: Object.fromEntries(Object.entries(draft.providers).map(([id, p]) => [id, {
      name: p.name.trim(), provider: p.provider, base_url: p.base_url.trim(),
      models: Object.fromEntries(Object.entries(p.models).map(([key, model]) => [key, { name: model.name.trim(), supports_vision: model.supports_vision }])),
      ...(p.clear_api_key ? { api_key: "" } : p.api_key.trim() ? { api_key: p.api_key.trim() } : {}),
    }])),
    routing: Object.fromEntries(aiPurposes.map(({ key }) => [key, {
      provider_id: draft.routing[key].provider_id, model_id: draft.routing[key].model_id,
      ...(typeof draft.routing[key].supports_vision === "boolean" ? { supports_vision: draft.routing[key].supports_vision } : {}),
      ...(draft.routing[key].reasoning_effort ? { reasoning_effort: draft.routing[key].reasoning_effort } : {}),
    }])) as Record<AIPurpose, AIProviderRoute>,
    vision: { ...draft.vision }, revision: draft.revision,
    ...(draft.services ? { services: {
      default: { ...draft.services.default },
      embedding: { ...draft.services.embedding, model_id: draft.services.embedding.model_id.trim() },
      reranking: { ...draft.services.reranking, model_id: draft.services.reranking.model_id.trim(), endpoint: draft.services.reranking.endpoint.trim() },
    } } : {}),
  };
}
/** Incremental addition never resets existing names or capabilities. */
export function addProviderModels(draft: AIProvidersDraft, id: string, ids: string[]) {
  const provider = draft.providers[id];
  for (const raw of ids) {
    const key = raw.trim();
    if (key && key.length <= 256 && !/[\x00-\x1f\x7f]/.test(key) && !Object.prototype.hasOwnProperty.call(provider.models, key)) Object.defineProperty(provider.models, key, { value: { name: "", supports_vision: false }, enumerable: true, configurable: true, writable: true });
  }
}
export function modelAssignments(draft: AIProvidersDraft, id: string, model?: string): string[] {
  const assignments = aiPurposes.filter(({ key }) => draft.routing[key].provider_id === id && (model === undefined || draft.routing[key].model_id === model)).map(p => p.label);
  const services = draft.services;
  if (services) {
    if (services.default.provider_id === id && (model === undefined || services.default.model_id === model)) assignments.push("默认模型");
    if (model === undefined && services.embedding.provider_id === id) assignments.push("嵌入模型");
    if (model === undefined && services.reranking.provider_id === id) assignments.push("重排模型");
  }
  return assignments;
}
export function validateProviders(draft: AIProvidersDraft): string | undefined {
  for (const p of Object.values(draft.providers)) {
    if (!p.name.trim()) return "请填写厂商名称";
    try {
      const u = new URL(p.base_url.trim());
      if (!["http:", "https:"].includes(u.protocol) || u.username || u.password || u.search || u.hash) throw new Error();
    } catch { return `「${p.name}」的 API 地址需为不含账号、密码和查询参数的 HTTP(S) 地址`; }
    for (const key of Object.keys(p.models)) if (!key.trim() || key !== key.trim() || key.length > 256 || /[\x00-\x1f\x7f]/.test(key)) return "模型 ID 无效";
  }
  for (const { key, label } of aiPurposes) {
    const route = draft.routing[key];
    if (route.provider_id && !draft.providers[route.provider_id]?.models[route.model_id]) return `${label}需要选择厂商下已添加的模型`;
    if (!route.provider_id && route.model_id) return `${label}需要先选择厂商`;
  }
  const services = draft.services;
  if (services) {
    const { default: fallback, embedding, reranking } = services;
    if (fallback.provider_id && !Object.prototype.hasOwnProperty.call(draft.providers[fallback.provider_id]?.models || {}, fallback.model_id)) {
      return "默认模型需要选择厂商下已添加的模型";
    }
    for (const binding of [embedding, reranking]) {
      if (binding.provider_id && (!draft.providers[binding.provider_id] || !binding.model_id.trim())) return "请选择检索厂商并填写模型 ID";
    }
    if (reranking.provider_id && !reranking.endpoint.trim()) return "请填写重排接口 URL";
    if (!Number.isInteger(embedding.dimension) || embedding.dimension <= 0 || !Number.isInteger(reranking.final_k)) return "请核对向量维度和重排条数";
  }
  return undefined;
}
