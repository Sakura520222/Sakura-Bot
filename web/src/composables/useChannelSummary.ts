import { ref } from "vue";
import { useMessage } from "naive-ui";
import { generateSummary } from "@/api/modules";

export function useChannelSummary() {
  const message = useMessage();
  const generating = ref(new Set<string>());

  async function handleGenerate(channel: string) {
    if (generating.value.has(channel)) return;
    generating.value.add(channel);
    try {
      const result = await generateSummary(channel);
      if (result.success) {
        message.success(result.message || "总结生成成功");
      } else {
        message.error(result.message || "总结生成失败");
      }
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : "生成总结请求失败");
    } finally {
      generating.value.delete(channel);
    }
  }

  return { generating, handleGenerate };
}
