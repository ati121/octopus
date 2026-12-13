export type LogContentKind = 'request' | 'response';

const requestPreviewMaxBytes = 32 * 1024;
export const requestPreviewMarker = '\n\n...[truncated]\n\n';
type ContentPreview = { text: string; gap: number };

function record(value: unknown): Record<string, unknown> | undefined {
    return value !== null && typeof value === 'object' && !Array.isArray(value)
        ? value as Record<string, unknown>
        : undefined;
}

// 只提取对话文本，不把思考、工具参数、图片 Base64 等当作最终消息。
function messageText(value: unknown): string {
    if (typeof value === 'string') return value;
    if (!Array.isArray(value)) {
        const block = record(value);
        if (!block || block.thought === true) return '';
        if (block.type === 'refusal' && typeof block.refusal === 'string') return block.refusal;
        if (block.type !== undefined && !['text', 'input_text', 'output_text'].includes(String(block.type))) return '';
        if (typeof block.text === 'string') return block.text;
        if (Array.isArray(block.parts)) return messageText(block.parts);
        if (Array.isArray(block.content)) return messageText(block.content);
        return '';
    }
    return value.map((part) => {
        const block = record(part);
        if (!block || block.thought === true) return '';
        if (block.type === 'refusal' && typeof block.refusal === 'string') return block.refusal;
        if (block.type !== undefined && !['text', 'input_text', 'output_text'].includes(String(block.type))) return '';
        if (typeof block.text === 'string') return block.text;
        if (Array.isArray(block.parts)) return messageText(block.parts);
        if (Array.isArray(block.content)) return messageText(block.content);
        return '';
    }).filter(Boolean).join('\n\n');
}

function lastMessage(messages: unknown[], roles: string[]): Record<string, unknown> | undefined {
    for (let i = messages.length - 1; i >= 0; i--) {
        const message = record(messages[i]);
        if (message && roles.includes(String(message.role).trim().toLowerCase())) return message;
    }
    return undefined;
}

function boundedRequestPreview(text: string, gapBytes = 0): ContentPreview {
    if (!gapBytes && text.length * 3 <= requestPreviewMaxBytes) return { text, gap: -1 };
    const encoder = new TextEncoder();
    const decoder = new TextDecoder('utf-8', { ignoreBOM: true });
    const front = encoder.encode(text.slice(0, requestPreviewMaxBytes + 1));
    if (front.length <= requestPreviewMaxBytes) {
        // 将服务端记录的字节偏移换成 JS 字符串下标。原文本身也可能含有相同标记。
        if (gapBytes > 0 && front[gapBytes] === 0x0a) {
            const gap = decoder.decode(front.subarray(0, gapBytes)).length;
            if (text.startsWith(requestPreviewMarker, gap)) return { text, gap };
        }
        return { text, gap: -1 };
    }

    // 旧记录按后端的 UTF-8 字节预算保留首尾。只编码有机会进入预览的范围。
    const keep = Math.floor((requestPreviewMaxBytes - requestPreviewMarker.length) / 2);
    const back = encoder.encode(text.slice(-keep));
    let end = keep;
    let start = back.length - keep;
    while ((front[end] & 0xc0) === 0x80) end--;
    while ((back[start] & 0xc0) === 0x80) start++;
    const head = decoder.decode(front.subarray(0, end));
    const tail = decoder.decode(back.subarray(start));
    return { text: head + requestPreviewMarker + tail, gap: head.length };
}

function latestUserTurnText(messages: unknown[], contentKey: 'content' | 'parts'): string | undefined {
    const isUser = (index: number) => String(record(messages[index])?.role).trim().toLowerCase() === 'user';
    let end = messages.length;
    while (end > 0 && !isUser(end - 1)) end--;
    if (end === 0) return undefined;

    let start = end;
    while (start > 0 && isUser(start - 1)) start--;
    const texts: string[] = [];
    for (let i = start; i < end; i++) {
        const text = messageText(record(messages[i])?.[contentKey]);
        if (text) texts.push(text);
    }
    return texts.join('\n\n');
}

function extractLogText(value: unknown, kind: LogContentKind): string {
    if (typeof value === 'string') return value;
    const body = record(value);
    if (!body) return '';
    // 原始请求的 JSON 前缀可能只含系统提示或旧消息，仅在详细内容里展示。
    if (body._truncated === true && typeof body._preview === 'string') return kind === 'request' ? '' : body._preview;

    if (kind === 'request') {
        if (Array.isArray(body.messages)) {
            const latestUser = latestUserTurnText(body.messages, 'content');
            if (latestUser !== undefined) return latestUser;
        }
        if (typeof body.input === 'string') return body.input;
        if (Array.isArray(body.input)) {
            const latestUser = latestUserTurnText(body.input, 'content');
            if (latestUser !== undefined) return latestUser;
        }
        if (Array.isArray(body.contents)) {
            const latestUser = latestUserTurnText(body.contents, 'parts');
            if (latestUser !== undefined) return latestUser;
        }
        return typeof body.prompt === 'string' ? body.prompt : '';
    }

    if (Array.isArray(body.choices) && body.choices.length > 0) {
        const choice = record(body.choices[body.choices.length - 1]);
        const message = record(choice?.message) ?? record(choice?.delta);
        return messageText(message?.content) || messageText(message?.refusal) || messageText(choice?.text);
    }
    if (Array.isArray(body.output)) {
        return messageText(lastMessage(body.output, ['assistant'])?.content);
    }
    if (typeof body.output_text === 'string') return body.output_text;
    if (Array.isArray(body.candidates) && body.candidates.length > 0) {
        const candidate = record(body.candidates[body.candidates.length - 1]);
        return messageText(record(candidate?.content)?.parts);
    }
    return messageText(body.content);
}

/** 预览本轮用户输入或最后一条模型输出。gap 是省略标记的字符串下标，-1 表示完整。 */
export function getLogPreview(value: unknown, kind: LogContentKind, requestPreview?: string, gapBytes?: number): ContentPreview {
    if (kind === 'response') return { text: extractLogText(value, kind), gap: -1 };
    if (requestPreview) return boundedRequestPreview(requestPreview, gapBytes);
    return boundedRequestPreview(extractLogText(value, kind));
}

export function getLogContentPreview(value: unknown, kind: LogContentKind, requestPreview?: string): string {
    return getLogPreview(value, kind, requestPreview).text;
}

// 按 UTF-16 边界分页时，避免把 emoji 等字符的代理对截成两半。
export function textBoundary(text: string, offset: number): number {
    if (offset > 0 && offset < text.length && /[\uDC00-\uDFFF]/.test(text[offset]) && /[\uD800-\uDBFF]/.test(text[offset - 1])) {
        return offset - 1;
    }
    return offset;
}
