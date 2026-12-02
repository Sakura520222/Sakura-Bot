import api from "./client";

export interface DeploymentSetting {
  key: string;
  kind: "text" | "integer" | "url";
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

export async function readDeploymentSettings() {
  return (await api.get<{ data: DeploymentSettings }>(path)).data.data;
}

export async function saveDeploymentSettings(version: number, changes: Record<string, string | null>) {
  return (await api.put<{ data: DeploymentSettings }>(path, { version, changes })).data.data;
}

export async function applyDeploymentSettings(version: number) {
  return (await api.post<{ data: { active_version: number } }>(path + "/apply", { version })).data.data.active_version;
}
