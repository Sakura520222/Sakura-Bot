import api from "./client";

export type DeploymentSettingsScope = "general" | "merchant";

export interface DeploymentSetting {
  key: string;
  kind: "text" | "integer" | "url" | "enum" | "json";
  set: boolean;
  secret: boolean;
  value?: string;
}

export interface DeploymentSettings {
  version: number;
  applied_version: number;
  active_version: number;
  pending: boolean;
  can_apply: boolean;
  settings: DeploymentSetting[];
}

const path = "/v1/admin/deployment-settings";

function requestOptions(scope: DeploymentSettingsScope, signal?: AbortSignal) {
  return { params: scope === "merchant" ? { scope } : undefined, signal };
}

export async function readDeploymentSettings(scope: DeploymentSettingsScope, signal?: AbortSignal) {
  return (await api.get<{ data: DeploymentSettings }>(path, requestOptions(scope, signal))).data.data;
}

export async function saveDeploymentSettings(scope: DeploymentSettingsScope, version: number, changes: Record<string, string | null>, signal?: AbortSignal) {
  return (await api.put<{ data: DeploymentSettings }>(path, { version, changes }, requestOptions(scope, signal))).data.data;
}

export async function applyDeploymentSettings(scope: DeploymentSettingsScope, version: number, signal?: AbortSignal) {
  return (await api.post<{ data: { active_version: number } }>(path + "/apply", { version }, requestOptions(scope, signal))).data.data.active_version;
}
