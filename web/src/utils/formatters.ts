/**
 * 公共工具函数
 */

/**
 * 频道统一标签。用户名在前，随后显示频道名称。
 */
export function getChannelName(reference?: string | number | null, username?: string | null, title?: string | null): string {
  const raw = String(reference ?? "").trim();
  const link = /^(?:https?:\/\/)?(?:www\.)?(?:t\.me|telegram\.me)\/(.+)$/i.exec(raw);
  const ref = (link?.[1] ?? raw).split(/[?#]/)[0].replace(/\/+$/, "");
  const explicit = username?.trim().replace(/^@/, "");
  const publicRef = link || raw.startsWith("@")
    ? /^(?:s\/)?@?([A-Za-z0-9_]+)(?:\/\d+)?$/.exec(ref)?.[1]
    : undefined;
  const handle = validChannelHandle(explicit) ? explicit : validChannelHandle(publicRef) ? publicRef : undefined;
  const name = title?.trim();
  if (handle && name) return "@" + handle + " · " + name;
  if (handle) return "@" + handle;
  if (name) return name;
  const numeric = /^(?:c\/)?(-?\d+)(?:\/.*)?$/.exec(ref);
  if (numeric) return "ID " + numeric[1];
  return raw || "-";
}

function validChannelHandle(value: string | undefined): value is string {
  return !!value && /^(?!c$|joinchat$)[A-Za-z_][A-Za-z0-9_]*$/i.test(value);
}

/**
 * 格式化运行时长
 * @param seconds 总秒数
 * @returns 人类可读的时长字符串
 */
export function formatUptime(seconds: number | undefined): string {
  if (!seconds) return "未知";
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  if (h > 24) return `${Math.floor(h / 24)} 天 ${h % 24} 小时`;
  return `${h} 小时 ${m} 分钟`;
}
