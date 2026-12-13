import assert from 'node:assert/strict';
import test from 'node:test';
import { getLogContentPreview, textBoundary } from '../src/components/modules/log/content-preview.ts';
import { durationPairText, formatOutputSpeed, liveLogElapsedMs, observeLogTiming, outputSpeedTokensPerSecond } from '../src/lib/log-duration.ts';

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

test('从对象形文本块提取最近输入，没有用户消息时继续检查其他请求字段', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'user', content: [{ type: 'text', text: 'latest object text' }] },
    ] }, 'request'), 'latest object text');
    assert.equal(getLogContentPreview({ messages: [], input: 'fallback input' }, 'request'), 'fallback input');
});

test('后端提供的最近输入预览优先于请求正文截断前缀', () => {
    assert.equal(getLogContentPreview({ _truncated: true, _preview: '{"messages":[]' }, 'request', 'latest question'), 'latest question');
});

test('最新用户消息仅有图片时不误显示上一条用户输入', () => {
    assert.equal(getLogContentPreview({ messages: [
        { role: 'user', content: 'old question' },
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

test('请求正文被限制时显示受限正文的预览', () => {
    assert.equal(getLogContentPreview({
        _truncated: true,
        _original_bytes: 100000,
        _preview: '{"model":"gpt-4o",',
    }, 'request'), '{"model":"gpt-4o",');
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

test('首字到结束不足一秒时隐藏输出速度', () => {
    assert.equal(outputSpeedTokensPerSecond(1200, 680, 1679), null);
    assert.equal(formatOutputSpeed(1200, 680, 1680), '1200 tok/s');
    assert.equal(formatOutputSpeed(0, 680, 5360), null);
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
