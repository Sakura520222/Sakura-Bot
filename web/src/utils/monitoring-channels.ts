type ChannelIdentity = { username?: string | null; chatID: number };

const telegramChannelOffset = 1_000_000_000_000;

function referenceKey(reference: string): string {
  const key = reference.trim().toLowerCase()
    .replace(/^(?:https?:\/\/)?(?:www\.)?(?:t\.me|telegram\.me)\//, "")
    .replace(/^@/, "").replace(/\/+$/, "");
  const [first, second] = key.split("/");
  if (first === "c" && /^\d+$/.test(second ?? "")) return "c/" + second;
  if (first === "s" && second) return second;
  return first ?? "";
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
  const rawID = rawChannelID(chatID);
  const alias = username ? referenceKey(username) : "";
  return channels.find(({ url }) => {
    const key = referenceKey(url);
    return key === String(chatID) || key === String(rawID) || key === "c/" + rawID ||
      (alias !== "" && key === alias);
  });
}
