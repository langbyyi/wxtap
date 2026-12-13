// 关键词命中分段：把文本按命中位置切成 [未命中, 命中] 交替段，供模板渲染 <mark>。
// 与后端 query 过滤同口径：大小写不敏感；term 为空时整段未命中。
export interface HighlightSegment {
  text: string;
  hit: boolean;
}

export function splitHighlight(text: string, term: string): HighlightSegment[] {
  const needle = term.trim();
  if (!needle || !text) return [{ text, hit: false }];
  const escaped = needle.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const pattern = new RegExp(escaped, 'gi');
  const segments: HighlightSegment[] = [];
  let cursor = 0;
  for (let match = pattern.exec(text); match !== null; match = pattern.exec(text)) {
    const index = match.index;
    const hitText = match[0];
    if (!hitText) break;
    if (index > cursor) segments.push({ text: text.slice(cursor, index), hit: false });
    segments.push({ text: hitText, hit: true });
    cursor = index + hitText.length;
  }
  if (cursor < text.length) segments.push({ text: text.slice(cursor), hit: false });
  return segments.length ? segments : [{ text, hit: false }];
}
