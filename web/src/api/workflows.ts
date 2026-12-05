import api from "./client";

export type ActionKind = "notice" | "tag" | "wait" | "approval";
export interface FlowStep {
  kind: ActionKind;
  text?: string;
  seconds?: number;
}
export interface FlowDefinition {
  cron?: string;
  managed_chat_id?: string;
  name: string;
  trigger: string;
  contains: string;
  then: FlowStep[];
  otherwise: FlowStep[];
  allow_tags: boolean;
}
export interface FlowRule {
  id: string;
  version: number;
  enabled: boolean;
  definition: FlowDefinition;
}
export interface FlowRun {
  id: string;
  workflow_id: string;
  name: string;
  version: number;
  state: string;
  step: number;
  updated_at: number;
}
export interface BlockingFlowRun extends FlowRun {
  state: "failed" | "approval";
  asset_id: string;
  asset_name: string;
  queued_after: number;
  attempts: number;
  reason?: "execution_failed" | "definition_unavailable";
}
export interface BlockingFlowsPage {
  items: BlockingFlowRun[];
  next?: string;
  can_decide: boolean;
}
export interface FlowActivity {
  run_id: string;
  kind: string;
  detail: string;
  created_at: number;
}
export interface FlowOverview {
  tags: { asset_id: string; label: string }[] | null;
  items: FlowRule[] | null;
  runs: FlowRun[] | null;
  activity: FlowActivity[] | null;
}

export function flowPath(community: string) {
  return "/v1/communities/" + encodeURIComponent(community) + "/workflows";
}
export async function listFlows(community: string) {
  return (await api.get<{ data: FlowOverview }>(flowPath(community))).data.data;
}
export async function listBlockingFlows(community: string, after: string, signal: AbortSignal) {
  return (
    await api.get<{ data: BlockingFlowsPage }>(flowPath(community) + "/blocking", {
      params: after ? { after } : undefined,
      signal,
    })
  ).data.data;
}
export async function saveFlow(
  community: string,
  id: string,
  body: { version: number; enabled: boolean; definition: FlowDefinition },
) {
  const path = flowPath(community);
  const res = id
    ? await api.put(path + "/" + encodeURIComponent(id), body)
    : await api.post(path, body);
  return res.data.data as FlowRule;
}
export async function previewFlow(
  community: string,
  definition: FlowDefinition,
  sample: string,
) {
  return (
    await api.post<{ data: { branch: string; steps: FlowStep[] | null } }>(
      flowPath(community) + "/preview",
      { definition, sample },
    )
  ).data.data;
}
export async function startFlow(
  community: string,
  id: string,
  asset: string,
  key: string,
) {
  await api.post(
    flowPath(community) + "/" + encodeURIComponent(id) + "/runs",
    { managed_chat_id: asset },
    { headers: { "Idempotency-Key": key } },
  );
}
export async function decideFlow(
  community: string,
  run: Pick<FlowRun, "id" | "step">,
  decision: "approve" | "retry" | "cancel",
) {
  await api.post(
    flowPath(community) + "/runs/" + encodeURIComponent(run.id) + "/decision",
    { decision, expected_step: decision === "cancel" ? undefined : run.step },
  );
}

export async function removeFlow(community: string, rule: FlowRule) {
  await api.delete(flowPath(community) + "/" + encodeURIComponent(rule.id), {
    data: { version: rule.version },
  });
}
