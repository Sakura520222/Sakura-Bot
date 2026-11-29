import { h, type VNode } from "vue";

export interface TelegramTextEntity {
  type: string;
  offset: number;
  length: number;
  url?: string;
}

interface TextSpan {
  start: number;
  end: number;
  entity?: TelegramTextEntity;
  children: TextSpan[];
}

const tags: Record<string, string> = {
  bold: "strong", italic: "em", strikethrough: "s", underline: "u", code: "code",
  pre: "pre", blockquote: "blockquote", expandable_blockquote: "blockquote",
};

export function renderTelegramText(text: string, entities: TelegramTextEntity[] = []): VNode {
  const root: TextSpan = { start: 0, end: text.length, children: [] };
  const stack = [root];
  for (const entity of [...entities].sort((a, b) => a.offset - b.offset || b.length - a.length)) {
    const end = entity.offset + entity.length;
    if (entity.offset < 0 || entity.length < 1 || end > text.length) continue;
    while (stack.length > 1 && entity.offset >= stack[stack.length - 1].end) stack.pop();
    const parent = stack[stack.length - 1];
    if (end > parent.end) continue;
    const span: TextSpan = { start: entity.offset, end, entity, children: [] };
    parent.children.push(span);
    stack.push(span);
  }

  function render(span: TextSpan): VNode {
    const content: (VNode | string)[] = [];
    let offset = span.start;
    for (const child of span.children) {
      content.push(text.slice(offset, child.start), render(child));
      offset = child.end;
    }
    content.push(text.slice(offset, span.end));
    const entity = span.entity;
    const link = entity?.type === "url" ? text.slice(span.start, span.end) : entity?.url;
    if ((entity?.type === "url" || entity?.type === "text_link") && /^https?:\/\//i.test(link ?? "")) {
      return h("a", { href: link, rel: "noopener noreferrer", target: "_blank" }, content);
    }
    return h(entity ? tags[entity.type] ?? "span" : "div",
      entity?.type === "spoiler" ? { class: "preview-spoiler" } : {}, content);
  }

  return render(root);
}
