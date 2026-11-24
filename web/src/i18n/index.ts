import { readonly, ref } from "vue";
import zhCN from "./locales/zh-CN.json" with { type: "json" };
import enUS from "./locales/en-US.json" with { type: "json" };
import zhTW from "./locales/zh-TW.json" with { type: "json" };
import jaJP from "./locales/ja-JP.json" with { type: "json" };

export type SupportedLocale = "zh-CN" | "en-US" | "zh-TW" | "ja-JP";

export const SUPPORTED_LOCALES: readonly { code: SupportedLocale; label: string }[] = [
  { code: "zh-CN", label: "简体中文" },
  { code: "en-US", label: "English" },
  { code: "zh-TW", label: "繁體中文" },
  { code: "ja-JP", label: "日本語" },
];

const LOCALE_STORAGE_KEY = "sakura_bot_locale";

const catalogs: Record<SupportedLocale, Record<string, string>> = {
  "zh-CN": zhCN,
  "en-US": enUS,
  "zh-TW": zhTW,
  "ja-JP": jaJP,
};

export function normalizeLocale(raw: string | null | undefined): SupportedLocale | null {
  if (!raw) return null;
  const s = raw.trim().replace(/_/g, "-").toLowerCase();
  if (!s) return null;
  if (s === "zh-tw" || s === "zh-hk" || s === "zh-mo" || s.startsWith("zh-hant")) return "zh-TW";
  if (s === "zh" || s === "zh-cn" || s === "zh-sg" || s.startsWith("zh-hans")) return "zh-CN";
  if (s === "en" || s.startsWith("en-")) return "en-US";
  if (s === "ja" || s.startsWith("ja-")) return "ja-JP";
  return null;
}

function detectInitialLocale(): SupportedLocale {
  if (typeof window !== "undefined") {
    const saved = normalizeLocale(window.localStorage?.getItem(LOCALE_STORAGE_KEY));
    if (saved) return saved;
    const browser = normalizeLocale(window.navigator?.language);
    if (browser) return browser;
  }
  return "zh-CN";
}

const currentLocale = ref<SupportedLocale>(detectInitialLocale());

export function setLocale(locale: SupportedLocale) {
  currentLocale.value = locale;
  if (typeof window !== "undefined") {
    try {
      window.localStorage?.setItem(LOCALE_STORAGE_KEY, locale);
    } catch {
      // 忽略受限环境下的存储错误
    }
    if (typeof document !== "undefined") {
      document.documentElement.lang = locale;
    }
  }
}

export function translate(
  locale: SupportedLocale,
  key: string,
  params?: Record<string, string | number>,
): string {
  const raw = catalogs[locale]?.[key] ?? catalogs["zh-CN"]?.[key] ?? key;
  if (!params) return raw;
  return raw.replace(/\{([a-zA-Z0-9_]+)\}/g, (match, name) =>
    Object.prototype.hasOwnProperty.call(params, name) ? String(params[name]) : match,
  );
}

export function useI18n() {
  return {
    locale: readonly(currentLocale),
    locales: SUPPORTED_LOCALES,
    setLocale,
    t: (key: string, params?: Record<string, string | number>) =>
      translate(currentLocale.value, key, params),
  };
}
