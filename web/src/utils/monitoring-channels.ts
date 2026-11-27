type ChannelIdentity = { username?: string | null; chatID: number };

const telegramChannelOffset = 1_000_000_000_000;

function referenceKey(reference: string): string {
  const key = reference.trim().toLowerCase()
    .replace(/^(?:https?:\/\/)?(?:www\.)?(?:t\.me|telegram\.me)\//, "")
    .replace(/^@/, "").split(/[?#]/, 1)[0].replace(/\/+$/, "");
  const [first, second] = key.split("/");
  if (first === "c" && /^\d+$/.test(second ?? "")) return "c/" + second;
  if (first === "s" && second) return second;
  return first ?? "";
}

export function channelReferenceKey(reference: string | number): string {
  const key = referenceKey(String(reference));
  const numeric = /^(?:c\/)?(-?\d+)$/.exec(key);
  if (numeric) {
    const id = Number(numeric[1]);
    if (Number.isSafeInteger(id)) return "id:" + (id < -telegramChannelOffset ? rawChannelID(id) : id);
  }
  return key;
}

function rawChannelID(chatID: number): number {
  return -(chatID + telegramChannelOffset);
}

export function channelMonitorReference({ chatID, username }: ChannelIdentity): string {
  const alias = username?.trim().replace(/^@/, "");
  if (alias && /^[A-Za-z0-9_]+$/.test(alias)) return "https://t.me/" + alias;
  return "https://t.me/c/" + rawChannelID(chatID);
}

export function findMonitoredChannel<T extends { url: string }>(channels: readonly T[], { chatID, username }: ChannelIdentity): T | undefined {
  const id = channelReferenceKey(chatID);
  const alias = username ? channelReferenceKey(username) : "";
  return channels.find(({ url }) => {
    const key = channelReferenceKey(url);
    return key === id || (alias !== "" && key === alias);
  });
}
