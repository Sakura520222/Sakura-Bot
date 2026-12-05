import api from "./client";
import { useAuthSession } from "./auth";

export interface ChannelIndexEnrollment {
  enabled: boolean;
  revision: number;
  public_consent: boolean;
}

interface Result<T> {
  data: T;
}

function assetPath(community: string, asset: string) {
  return `/v1/communities/${encodeURIComponent(community)}/managed-chats/${encodeURIComponent(asset)}`;
}

function indexRequest() {
  const token = useAuthSession().session.value?.csrf_token;
  return { headers: token ? { "X-CSRF-Token": token } : undefined };
}

export async function getChannelIndexEnrollment(community: string, asset: string, signal: AbortSignal) {
  return (await api.get<Result<ChannelIndexEnrollment>>(`${assetPath(community, asset)}/channel-index`, { ...indexRequest(), signal })).data.data;
}

export async function setChannelIndexCapture(community: string, asset: string, revision: number, enabled: boolean) {
  const path = `${assetPath(community, asset)}/channel-index`;
  return enabled
    ? (await api.put<Result<ChannelIndexEnrollment>>(path, { revision, consent: true }, indexRequest())).data.data
    : (await api.delete<Result<ChannelIndexEnrollment>>(path, { ...indexRequest(), data: { revision } })).data.data;
}

export async function setChannelIndexPublication(community: string, asset: string, revision: number, enabled: boolean) {
  return (await api.put<Result<ChannelIndexEnrollment>>(`${assetPath(community, asset)}/channel-index/public-consent`, {
    revision,
    enabled,
    consent: enabled,
  }, indexRequest())).data.data;
}

export async function startChannelIndexHistory(community: string, asset: string, revision: number, device: string, days: number, max: number) {
  return (await api.post<Result<{ id: string }>>(`${assetPath(community, asset)}/edge-index-history`, {
    device_id: device,
    days,
    max_messages: max,
    index_revision: revision,
    consent: true,
  }, indexRequest())).data.data;
}
