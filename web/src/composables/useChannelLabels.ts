import { computed, onScopeDispose, shallowRef } from "vue";
import { getChannels, type ChannelInfo } from "@/api/modules";
import { getGuardBotChats, type BotChat } from "@/api/guard";
import { getChannelName } from "@/utils/formatters";
import { channelReferenceKey } from "@/utils/monitoring-channels";

interface ChannelMetadata {
  username?: string | null;
  title?: string | null;
}

/** Supplement legacy URL-based lists with channel metadata already visible to the same session. */
export function useChannelLabels() {
  const configured = shallowRef<readonly ChannelInfo[]>([]);
  const joined = shallowRef<readonly BotChat[]>([]);
  const directory = computed(() => {
    const index = new Map<string, ChannelMetadata>();
    const add = (keys: (string | number | null | undefined)[], record: ChannelMetadata) => {
      for (const value of keys) {
        if (value == null || value === "") continue;
        const key = channelReferenceKey(value);
        if (!key) continue;
        const previous = index.get(key);
        index.set(key, {
          username: record.username?.trim() || previous?.username,
          title: record.title?.trim() || previous?.title,
        });
      }
    };
    for (const row of joined.value) add([row.chat_id, row.username], row);
    for (const row of configured.value) add([row.url, row.chat_id, row.username], row);
    return index;
  });
  const setConfiguredChannels = (items: readonly ChannelInfo[]) => { configured.value = items; };
  const channelName = (reference: string | number | undefined | null, username?: string | null, title?: string | null) => {
    const metadata = reference == null ? undefined : directory.value.get(channelReferenceKey(reference));
    return getChannelName(reference, metadata?.username || username, metadata?.title || title);
  };
  const abort = new AbortController();
  onScopeDispose(() => abort.abort());
  async function fetchJoinedChannels() {
    // A first read can start discovery on older servers before the directory is populated.
    for (let attempt = 0; attempt < 4 && !abort.signal.aborted; attempt++) {
      const result = await getGuardBotChats(false, abort.signal);
      joined.value = [...Object.values(result.metadata || {}), ...(result.chats || [])];
      if (!result.discovering || attempt === 3) return;
      await new Promise<void>((resolve) => window.setTimeout(resolve, 900));
    }
  }
  let loading: Promise<void> | undefined;
  function loadJoinedChannels(): Promise<void> {
    if (!loading) {
      loading = fetchJoinedChannels().catch(() => {}).finally(() => { loading = undefined; });
    }
    return loading;
  }
  async function loadChannelLabels() {
    await Promise.allSettled([
      getChannels().then((result) => {
        if (result.success) setConfiguredChannels(result.data?.channels || []);
      }),
      loadJoinedChannels(),
    ]);
  }
  return { channelName, setConfiguredChannels, loadJoinedChannels, loadChannelLabels };
}
