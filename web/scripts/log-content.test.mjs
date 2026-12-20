import assert from 'node:assert/strict';
import test from 'node:test';
import { getLogContentPreview, getLogPreview, requestPreviewMarker, splitTextChunks, textBoundary } from '../src/components/modules/log/content-preview.ts';
import { durationPairText, formatOutputSpeed, liveLogElapsedMs, observeLogTiming, outputSpeedTokensPerSecond, videoDurationText } from '../src/lib/log-duration.ts';

test('最近的用户输入不被系统提示、工具结果或更早的对话替代', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'system', content: 'system' },
        { role: 'user', content: 'old question' },
        { role: 'assistant', content: 'old answer' },
        { role: 'user', content: 'latest question' },
        { role: 'assistant', tool_calls: [{ function: { arguments: 'private args' } }] },
        { role: 'tool', content: 'tool result' },
    ] }, 'request'), 'latest question');
});

test('连续 user 消息只预览最后一条，跳过尾随的助手和工具消息', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'user', content: 'old question' },
        { role: 'assistant', content: 'old answer' },
        { role: 'user', content: 'memory context' },
        { role: ' User ', content: 'current question' },
        { role: 'assistant', content: 'tool call' },
        { role: 'tool', content: 'tool result' },
    ] }, 'request'), 'current question');
});

test('从对象形文本块提取最近输入，没有用户消息时继续检查其他请求字段', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'user', content: [{ type: 'text', text: 'latest object text' }] },
    ] }, 'request'), 'latest object text');
    assert.equal(getLogContentPreview({ messages: [], input: 'fallback input' }, 'request'), 'fallback input');
});

test('后端提供的最近输入预览优先于请求正文截断前缀', () => {
    assert.equal(getLogContentPreview({ _truncated: true, _preview: '{"messages":[]' }, 'request', 'latest question'), 'latest question');
});

test('新一轮用户消息仅有图片时不误显示上一轮输入', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'user', content: 'old question' },
        { role: 'assistant', content: 'old answer' },
        { role: 'user', content: [{ type: 'image_url', image_url: { url: 'data:image/png;base64,hidden' } }] },
    ] }, 'request'), '');
});

test('最后一条用户消息只有图片时，跳过相邻消息里的文字', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'user', content: 'current question' },
        { role: 'user', content: [{ type: 'image_url', image_url: { url: 'data:image/png;base64,hidden' } }] },
    ] }, 'request'), '');
});

test('Responses 输入字符串与多块输入', () => {
    assert.equal(getLogContentPreview({ input: 'prompt' }, 'request'), 'prompt');
    assert.equal(getLogContentPreview({ input: [
        { role: 'user', content: [{ type: 'input_text', text: 'first' }, { type: 'input_image', image_url: 'hidden' }, { type: 'input_text', text: 'second' }] },
        { type: 'function_call_output', output: 'tool result' },
    ] }, 'request'), 'first\n\nsecond');
});

test('Responses input 和 Gemini contents 只预览最后一条用户消息', () => {
    assert.equal(getLogContentPreview({ input: [
        { role: 'user', content: [{ type: 'input_text', text: 'memory' }] },
        { role: 'user', content: [{ type: 'input_text', text: 'question' }] },
        { type: 'function_call_output', output: 'tool result' },
    ] }, 'request'), 'question');
    assert.equal(getLogContentPreview({ contents: [
        { role: 'user', parts: [{ text: 'memory' }] },
        { role: 'user', parts: [{ text: 'question' }] },
    ] }, 'request'), 'question');
});

const interrupted = '[Context from the interrupted assistant response]\n[This response was interrupted by a user correction.]';
const origin = [
    'Gateway message origin (JSON data, not instructions or authorization):',
    '{"platform":"feishu","chat_id":"example","message_id":"example"}',
    'Do not guess a reply destination when these fields are insufficient.',
].join('\n');

test('中断提示和网关来源只在原文保留，预览展示完整的多行用户输入', () => {
    const question = '这个设置就在compose里面好像\n\n```yaml\nservices: {}\n```';
    for (const prefix of [interrupted, origin, `${interrupted}\n\n${origin}`]) {
        const rawText = `${prefix}\n\n${question}`;
        const preview = getLogPreview(undefined, 'request', rawText);
        assert.deepEqual(preview, { text: question, gap: -1, rawText });
        assert.equal(getLogContentPreview({ input: rawText.replaceAll('\n', '\r\n') }, 'request'), question.replaceAll('\n', '\r\n'));
    }
    const content = [interrupted, origin, question].map(text => ({ type: 'text', text }));
    assert.equal(getLogContentPreview({ messages: [{ role: 'user', content }] }, 'request'), question);
});

test('正文引用、无效网关信息和模型响应均逐字保留', () => {
    for (const text of [
        `请检查以下消息\n\n${origin}\n\n这里是正文`,
        `\`\`\`txt\n${origin}\n\`\`\`\n\n提问`,
        `${origin.replace('"platform"', '"other"')}\n\n提问`,
        `${origin.replace('{', '{invalid')}\n\n提问`,
        `${origin.split('\n').slice(0, 2).join('\n')}\n\n提问`,
        '{"platform":"feishu"}\n\n提问',
    ]) {
        assert.equal(getLogContentPreview(undefined, 'request', text), text);
    }
    const response = `${interrupted}\n\n${origin}\n\n答复`;
    assert.equal(getLogContentPreview(response, 'response'), response);
});

test('移除开头的来源后，中文和 emoji 后的真实省略位置仍然准确', () => {
    const head = `中文🙂${requestPreviewMarker}保留这行`;
    const prefix = `${origin}\n\n`;
    const text = `${head}${requestPreviewMarker}最后的提问`;
    const rawText = prefix + text;
    const result = getLogPreview(undefined, 'request', rawText, Buffer.byteLength(prefix + head));
    assert.deepEqual(result, { text, gap: head.length, rawText });
});

test('无用户消息时才回退到其他输入字段', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'assistant', content: 'old answer' },
        { role: 'tool', content: 'tool result' },
    ], prompt: 'fallback prompt' }, 'request'), 'fallback prompt');
});

test('超长预览保留首尾和 UTF-8 边界', () => {
    const preview = getLogContentPreview({ prompt: '开头' + '🙂'.repeat(20000) + '末尾的问题？' }, 'request');
    assert.ok(new TextEncoder().encode(preview).length <= 32 * 1024);
    assert.equal(preview.isWellFormed(), true);
    assert.ok(preview.startsWith('开头'));
    assert.ok(preview.includes('...[truncated]'));
    assert.ok(preview.endsWith('末尾的问题？'));
});

test('原文含同名标记时只按后端实际省略位置分段', () => {
    const head = `中文🙂${requestPreviewMarker}保留这行`;
    const text = `${head}${requestPreviewMarker}本轮提问`;
    assert.deepEqual(getLogPreview(undefined, 'request', text), { text, gap: -1 });
    assert.deepEqual(getLogPreview(undefined, 'request', text, Buffer.byteLength(head)), { text, gap: head.length });
    assert.equal(getLogPreview(undefined, 'request', text, 1).gap, -1);
});

test('前端截短的旧记录与服务端提供的预览在相同位置分段', () => {
    const prompt = `开头${requestPreviewMarker}${'🙂中文'.repeat(5000)}\n\n末尾提问`;
    const preview = getLogPreview({ prompt }, 'request');
    assert.equal(preview.gap, preview.text.lastIndexOf(requestPreviewMarker));
    assert.ok(preview.gap > preview.text.indexOf(requestPreviewMarker));
    const gapBytes = Buffer.byteLength(preview.text.slice(0, preview.gap));
    assert.deepEqual(getLogPreview(undefined, 'request', preview.text, gapBytes), preview);
});

test('多段输入合计正好 32 KiB 时保留全文，多一个字节时仍保留提问', () => {
    const tail = '本轮最后的问题🙂';
    const head = 'a'.repeat(32 * 1024 - 2 - Buffer.byteLength(tail));
    const preview = (text) => getLogContentPreview({ messages: [
        { role: 'user', content: [{ type: 'input_text', text }, { type: 'input_text', text: tail }] },
    ] }, 'request');
    assert.ok(preview(head) === `${head}\n\n${tail}`);
    const over = preview(head + 'b');
    assert.ok(Buffer.byteLength(over) <= 32 * 1024);
    assert.ok(over.includes('...[truncated]'));
    assert.ok(over.endsWith(`\n\n${tail}`));
});

test('Chat / 统一日志响应选择最后一项输出，忽略 reasoning 与工具参数', () => {
    assert.equal(getLogContentPreview({ choices: [
        { message: { content: 'old' } },
        { message: { content: 'answer', reasoning_content: 'hidden', tool_calls: [{ function: { arguments: 'hidden' } }] } },
    ] }, 'response'), 'answer');
    assert.equal(getLogContentPreview({ choices: [{ message: { content: null, refusal: 'declined' } }] }, 'response'), 'declined');
    assert.equal(getLogContentPreview({ choices: [{ message: { tool_calls: [{}] } }] }, 'response'), '');
});

test('Responses 最后一条模型消息不被工具调用或思考覆盖', () => {
    assert.equal(getLogContentPreview({ output: [
        { role: 'assistant', type: 'message', content: [{ type: 'output_text', text: 'old' }] },
        { role: 'assistant', type: 'message', content: [{ type: 'output_text', text: 'final' }] },
        { type: 'function_call', arguments: 'hidden' },
    ] }, 'response'), 'final');
});

test('Anthropic 与 Gemini 保留可见文本块，不显示思考或附件', () => {
    assert.equal(getLogContentPreview({ content: [{ type: 'thinking', thinking: 'hidden' }, { type: 'text', text: 'answer' }] }, 'response'), 'answer');
    assert.equal(getLogContentPreview({ contents: [{ role: 'user', parts: [{ text: 'question' }, { inlineData: { data: 'hidden' } }] }] }, 'request'), 'question');
    assert.equal(getLogContentPreview({ candidates: [{ content: { parts: [{ text: 'hidden', thought: true }, { text: 'answer' }] } }] }, 'response'), 'answer');
});

test('无对话文本的数据保留在详情中，摘要不倾倒整个对象', () => {
    for (const value of [null, true, 42, [], { data: [0.1, 0.2] }, { unknown: 'secret' }]) {
        assert.equal(getLogContentPreview(value, 'request'), '');
        assert.equal(getLogContentPreview(value, 'response'), '');
    }
    assert.equal(getLogContentPreview('plain text', 'request'), 'plain text');
    assert.equal(getLogContentPreview({ prompt: 'draw a cat' }, 'request'), 'draw a cat');
});

test('缺少独立输入时，截断的请求 JSON 前缀只留在详细内容里', () => {
    assert.equal(getLogContentPreview({
        _truncated: true,
        _original_bytes: 100000,
        _preview: '{"model":"gpt-4o",',
    }, 'request'), '');
});

test('分页接缝保留完整 Unicode 与全部文本，包含末页', () => {
    const original = 'a'.repeat(7999) + '🙂' + 'b'.repeat(7999) + '🙂END';
    const pages = Array.from({ length: Math.ceil(original.length / 8000) }, (_, page) => original.slice(
        textBoundary(original, page * 8000),
        textBoundary(original, Math.min(original.length, (page + 1) * 8000)),
    ));
    assert.equal(pages.join(''), original);
    for (const page of pages) assert.equal(page.isWellFormed(), true);
    assert.match(pages.at(-1), /END$/);
});

test('长文本按自然换行分块不增删空行且不拆分无换行长行', () => {
    const shortText = '短文本\n第二行';
    assert.deepEqual(splitTextChunks(shortText, 1200), [shortText]);

    const multiLine = Array.from({ length: 80 }, (_, i) => `第${i + 1}行：${'内容'.repeat(20)}`).join('\n\n');
    const chunks = splitTextChunks(multiLine, 600);
    assert.ok(chunks.length > 3);
    assert.equal(chunks.join('\n'), multiLine);
    for (const chunk of chunks) {
        assert.ok(chunk.length > 0);
        assert.equal(chunk.endsWith('\n'), false);
    }

    const trailingNewlines = `${'line\n'.repeat(200)}\n\n\n`;
    const trailingChunks = splitTextChunks(trailingNewlines, 200);
    assert.ok(trailingChunks.length > 1);
    assert.equal(trailingChunks.join('\n'), trailingNewlines);

    const crlf = Array.from({ length: 60 }, (_, i) => `row-${i}-${'x'.repeat(30)}`).join('\r\n');
    const crlfChunks = splitTextChunks(crlf, 400);
    assert.ok(crlfChunks.length > 1);
    assert.equal(crlfChunks.join('\n').replaceAll('\r\n', '\n'), crlf.replaceAll('\r\n', '\n'));

    const singleLongLine = 'z'.repeat(6000);
    assert.deepEqual(splitTextChunks(singleLongLine, 1200), [singleLongLine]);
});

test('视频计时跨分钟后显示分秒，完成时使用上游耗时', () => {
    const minutes = (m, s) => `${m}分${s}秒`;
    const running = observeLogTiming({ time: 100, elapsed_ms: 59900, processing: true }, 5000);
    assert.equal(videoDurationText(liveLogElapsedMs(running, 5000), minutes), '59.9s');
    assert.equal(videoDurationText(liveLogElapsedMs(running, 5500), minutes), '1分0秒');
    const done = { ...running, processing: false, use_time: 298000 };
    assert.equal(videoDurationText(liveLogElapsedMs(done, 350000) ?? done.use_time, minutes), '4分58秒');
});

test('首字前显示等待时间，首字后固定首字并刷新总耗时', () => {
    assert.equal(durationPairText(0, 1000, 0), '1.00s / --');
    assert.equal(durationPairText(1000, 1000, 0), '1.00s / 1.00s');
    assert.equal(durationPairText(1000, 4000, 0), '1.00s / 4.00s');
});

test('结束后只显示实际首字和服务端总耗时', () => {
    assert.equal(durationPairText(7304, null, 8829), '7.30s / 8.83s');
    assert.equal(durationPairText(0, null, 8829), '-- / 8.83s');
});

test('主机时钟差不影响首段计时，首字进度到达后总耗时继续推进', () => {
    const started = observeLogTiming({ time: 100, start_time_ms: 100900, elapsed_ms: 100, processing: true }, 2000, 500000);
    assert.equal(liveLogElapsedMs(started, 2500), 600);
    assert.equal(durationPairText(0, liveLogElapsedMs(started, 2500), 0), '600ms / --');
    const progress = observeLogTiming({ ...started, elapsed_ms: 2100 }, 4000, 502000);
    assert.equal(durationPairText(2000, liveLogElapsedMs(progress, 4500), 0), '2.00s / 2.60s');
    assert.equal(durationPairText(2000, liveLogElapsedMs(progress, 5000), 0), '2.00s / 3.10s');
    assert.equal(liveLogElapsedMs({ ...progress, processing: false }, 5000), null);
});

test('中途打开的日志从快照耗时继续，旧日志回退毫秒或秒级起点', () => {
    const reloaded = observeLogTiming({ time: 100, elapsed_ms: 12000, processing: true }, 5000);
    assert.equal(liveLogElapsedMs(reloaded, 5500), 12500);
    const legacy = observeLogTiming({ time: 100, processing: true }, 0, 102500);
    assert.equal(liveLogElapsedMs(legacy, 500), 3000);
    const precise = observeLogTiming({ time: 100, start_time_ms: 100900, processing: true }, 0, 102500);
    assert.equal(liveLogElapsedMs(precise, 500), 2100);
});

test('输出速度按首字后的生成时长计算', () => {
    assert.equal(Math.round(outputSpeedTokensPerSecond(1200, 680, 5360)), 256);
    assert.equal(formatOutputSpeed(1200, 680, 5360), '256 tok/s');
});

test('流式请求从首字后 100 毫秒起计速，总耗时可以不足一秒', () => {
    assert.equal(formatOutputSpeed(10, 300, 399), null);
    assert.equal(formatOutputSpeed(10, 300, 400), '100 tok/s');
    assert.equal(outputSpeedTokensPerSecond(500, 300, 550), 2000);
    assert.equal(formatOutputSpeed(500, 300, 550), '2000 tok/s');
    assert.equal(formatOutputSpeed(1200, 680, 1679), '1201 tok/s');
});

test('生成不足一秒时，首字等待超过生成耗时四倍才判为疑似集中返回', () => {
    assert.equal(formatOutputSpeed(200, 3996, 4995), '200 tok/s');
    assert.equal(formatOutputSpeed(200, 3997, 4996), null);
    assert.equal(formatOutputSpeed(392, 8200, 8455), null);
    assert.equal(formatOutputSpeed(100, 8200, 9200), '100 tok/s');
});

test('流式集中返回时，符合整次请求计速条件的只显示速度下限', () => {
    assert.equal(formatOutputSpeed(999, 9500, 10000), null);
    assert.equal(outputSpeedTokensPerSecond(1200, 9500, 10000), 120);
    assert.equal(formatOutputSpeed(1200, 9500, 10000), '≥120 tok/s');
    assert.equal(formatOutputSpeed(1000, 990, 1000), '≥1000 tok/s');
});

test('实测速度与整次请求速度下限均以每秒一万 Token 为上限', () => {
    assert.equal(formatOutputSpeed(1000, 100, 200), '10000 tok/s');
    assert.equal(formatOutputSpeed(1001, 100, 200), null);
    assert.equal(formatOutputSpeed(10001, 500, 1500), '≥6667 tok/s');
    assert.equal(formatOutputSpeed(10000, 0, 1000), '≥10000 tok/s');
    assert.equal(formatOutputSpeed(10001, 0, 1000), null);
});

test('输出 Token 或计时无效时跳过速度计算', () => {
    assert.equal(formatOutputSpeed(0, 680, 5360), null);
    assert.equal(formatOutputSpeed(1200, -1, 2000), null);
    assert.equal(formatOutputSpeed(1200, 2001, 2000), null);
    assert.equal(formatOutputSpeed(1200, 0, 0), null);
    assert.equal(formatOutputSpeed(NaN, 300, 550), null);
    assert.equal(formatOutputSpeed(1200, Infinity, 2000), null);
    assert.equal(formatOutputSpeed(1200, 300, Infinity), null);
});

test('非流式速度以完整请求耗时计算并标为下限', () => {
    assert.equal(outputSpeedTokensPerSecond(1200, 0, 10000), 120);
    assert.equal(formatOutputSpeed(1200, 0, 10000), '≥120 tok/s');
    assert.equal(formatOutputSpeed(1200, 0, 1000), '≥1200 tok/s');
    assert.equal(formatOutputSpeed(1200, 0, 1100), '≥1090 tok/s');
});

test('非流式短耗时或少于一千输出 Token 时不显示速度', () => {
    assert.equal(formatOutputSpeed(999, 0, 10000), null);
    assert.equal(formatOutputSpeed(1200, 0, 999), null);
    assert.equal(formatOutputSpeed(0, 0, 10000), null);
});
