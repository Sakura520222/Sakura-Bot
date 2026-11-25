import client from "./client";

export interface CustomBot {
  id: string;
  bot_id: number;
  username: string;
  display_name: string;
  generation: number;
  status: "pending" | "active" | "disabling" | "disabled";
  last_error?: "upstream" | "rejected" | "rate_limited";
  next_retry?: number;
}
interface ListResult { enabled: boolean; eligible: boolean; items: CustomBot[] }
const base = "/v1/telegram/custom-bots";

export async function listCustomBots() {
  const { data } = await client.get<{ data: ListResult }>(base);
  return data.data;
}
export async function configureCustomBot(token: string, bot?: CustomBot) {
  if (bot) {
    await client.put(base + "/" + encodeURIComponent(bot.id), { token, generation: bot.generation });
  } else {
    await client.post(base, { token });
  }
}
export async function disableCustomBot(bot: CustomBot) {
  await client.delete(base + "/" + encodeURIComponent(bot.id), { data: { generation: bot.generation } });
}
