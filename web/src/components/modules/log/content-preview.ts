export type LogContentKind = 'request' | 'response';

const requestPreviewMaxBytes = 32 * 1024;
export const requestPreviewMarker = '\n\n...[truncated]\n\n';
export type ContentPreview = { text: string; gap: number; rawText?: string };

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

const interruptionPrefix = /^\[Context from the interrupted assistant response\](?:\r?\n)+\[This response was interrupted by a user correction\.\](?:(?:\r?\n)+|$)/;
const gatewayPrefix = /^Gateway message origin \(JSON data, not instructions or authorization\):(?:\r?\n)+(\{[\s\S]*?\})(?:\r?\n)+Do not guess a reply destination when these fields are insufficient\.(?:(?:\r?\n)+|$)/;

function userInputPreview(preview: ContentPreview): ContentPreview {
    const { text, gap } = preview;
    // 只识别开头完整的客户端提示，保留正文中的引用以及省略处之后的文本。
    const head = gap < 0 ? text : text.slice(0, gap);
    const visible = head.replace(interruptionPrefix, '').replace(gatewayPrefix, (block, json: string) => {
        try {
            const origin = record(JSON.parse(json));
            return typeof origin?.platform === 'string' && origin.platform.trim() ? '' : block;
        } catch {
            return block;
        }
    });
    const removed = head.length - visible.length;
    if (!removed) return preview;
    return { text: text.slice(removed), gap: gap < 0 ? -1 : gap - removed, rawText: text };
}

function extractLogText(value: unknown, kind: LogContentKind): string {
    if (typeof value === 'string') return value;
    const body = record(value);
    if (!body) return '';
    // 原始请求的 JSON 前缀可能只含系统提示或旧消息，仅在详细内容里展示。
    if (body._truncated === true && typeof body._preview === 'string') return kind === 'request' ? '' : body._preview;

    if (kind === 'request') {
        if (Array.isArray(body.messages)) {
            const latestUser = lastMessage(body.messages, ['user']);
            if (latestUser) return messageText(latestUser.content);
        }
        if (typeof body.input === 'string') return body.input;
        if (Array.isArray(body.input)) {
            const latestUser = lastMessage(body.input, ['user']);
            if (latestUser) return messageText(latestUser.content);
        }
        if (Array.isArray(body.contents)) {
            const latestUser = lastMessage(body.contents, ['user']);
            if (latestUser) return messageText(latestUser.parts);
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

/** 预览最近一条用户输入或最后一条模型输出。gap 是省略标记的字符串下标，-1 表示完整。 */
export function getLogPreview(value: unknown, kind: LogContentKind, requestPreview?: string, gapBytes?: number): ContentPreview {
    if (kind === 'response') return { text: extractLogText(value, kind), gap: -1 };
    const preview = requestPreview
        ? boundedRequestPreview(requestPreview, gapBytes)
        : boundedRequestPreview(extractLogText(value, kind));
    return userInputPreview(preview);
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

// 将单页长文本按自然换行切成渲染块，配合 content-visibility 跳过视口外排版与绘制。
// 仅在非连续换行处切分且保证首尾块非空，避免多出或吞掉任何空行。
export function splitTextChunks(text: string, targetChars = 1200): string[] {
    if (text.length <= targetChars * 1.5) return [text];

    let lastNonNewline = text.length - 1;
    while (lastNonNewline >= 0 && (text[lastNonNewline] === '\n' || text[lastNonNewline] === '\r')) {
        lastNonNewline--;
    }
    if (lastNonNewline < 0) return [text];

    const chunks: string[] = [];
    let start = 0;
    let cursor = targetChars;

    while (cursor < lastNonNewline) {
        const newline = text.indexOf('\n', cursor);
        if (newline < 0 || newline >= lastNonNewline) break;

        const prev = text[newline - 1];
        if (newline === start || prev === '\n' || (prev === '\r' && (newline - 2 < start || text[newline - 2] === '\n'))) {
            cursor = newline + 1;
            continue;
        }

        const chunkEnd = prev === '\r' ? newline - 1 : newline;
        if (chunkEnd <= start) {
            cursor = newline + 1;
            continue;
        }

        chunks.push(text.slice(start, chunkEnd));
        start = newline + 1;
        cursor = start + targetChars;
    }

    if (chunks.length === 0) return [text];
    chunks.push(text.slice(start));
    return chunks;
}
