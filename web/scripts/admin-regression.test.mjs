import assert from 'node:assert/strict';
import test from 'node:test';
import { QueryClient } from '@tanstack/react-query';
import { insertLiveLog, mergeLogPages, newestFirst } from '../src/lib/log-cursor.ts';
import { channelSyncQueries, syncOutcome } from '../src/lib/channel-sync.ts';
import { recentStats, validStatsInterval } from '../src/lib/stats-period.ts';
import { listState } from '../src/lib/list-state.ts';

const row = (id) => ({ id, time: 100 });
const descending = (n) => Array.from({ length: n }, (_, i) => row(n - i));

test('同秒推送后，整页和已有下一页都按新的连续边界翻页', () => {
    for (const n of [10, 20]) {
        const first = descending(n).slice(0, 10);
        const [page] = insertLiveLog([{ logs: first, has_more: n > 10, next_cursor: first.at(-1) }], row(n + 1), 10);
        assert.equal(page.has_more, true);
        assert.deepEqual(page.next_cursor, row(n - 8));
        const next = descending(n).filter((x) => newestFirst(x, page.next_cursor) > 0);
        assert.deepEqual([...page.logs, ...next], descending(n + 1));
    }
});

test('处理中视频保留在连续窗口外，不越过被挤出的记录，重复事件和后续页去重', () => {
    const video = { ...row(1), video: {}, processing: true };
    let pages = [{ logs: [row(3), row(2), video], has_more: false }];
    for (const id of [4, 5, 5]) pages = insertLiveLog(pages, row(id), 3);
    assert.deepEqual(pages[0].logs, [row(5), row(4), row(3), video]);
    assert.deepEqual(pages[0].next_cursor, row(3));
    pages.push({ logs: [row(2), { ...video, processing: false }], has_more: false });
    const merged = mergeLogPages(pages);
    assert.deepEqual(merged.map(({ id }) => id), [5, 4, 3, 2, 1]);
    assert.equal(merged.at(-1).processing, false);
    pages = insertLiveLog(pages, { ...video, processing: false }, 3);
    assert.deepEqual(pages.flatMap((p) => p.logs.map((r) => r.id)), [5, 4, 3, 2, 1]);
    assert.equal(pages[1].logs.at(-1).processing, false);
    assert.equal(pages[1].has_more, false);
});

test('多页滚动时远端处理中视频不改变连续游标，跨页推送后仍能读回所有记录', () => {
    const video = { ...row(1), video: {}, processing: true };
    const source = [...descending(12).slice(0, 11), video];
    let pages = [0, 3].map((start) => ({ logs: source.slice(start, start + 3), has_more: true }));
    for (const log of [video, row(13), row(14)]) pages = insertLiveLog(pages, log, 3);
    assert.deepEqual(pages.map((page) => page.next_cursor), [row(12), row(9)]);
    assert.deepEqual(pages[1].logs, [row(11), row(10), row(9), video]);
    const cursor = pages[1].next_cursor;
    const remaining = source.filter((log) => newestFirst(log, cursor) > 0);
    for (let i = 0; i < remaining.length; i += 3) {
        pages.push({ logs: remaining.slice(i, i + 3), has_more: i + 3 < remaining.length });
    }
    assert.deepEqual(mergeLogPages(pages), [row(14), row(13), ...source]);
});

test('同步结果兼容旧响应，部分成功后立即使渠道、候选和分组缓存失效', async () => {
    assert.equal(syncOutcome(null), 'success');
    assert.equal(syncOutcome({ code: 200 }), 'success');
    assert.equal(syncOutcome({ succeeded: 0, failed: 0 }), 'empty');
    assert.equal(syncOutcome({ succeeded: 0, failed: 1 }), 'failed');
    assert.equal(syncOutcome({ succeeded: 1, failed: 1 }), 'partial');
    assert.equal(syncOutcome({ succeeded: 2, failed: 0 }), 'success');
    const client = new QueryClient();
    const keys = [['channels', 'list'], ['models', 'channel'], ['groups', 'list'], ['channels', 'last-sync-time']];
    for (const key of keys) client.setQueryData(key, ['old']);
    await Promise.all(channelSyncQueries.map((queryKey) => client.invalidateQueries({ queryKey })));
    for (const key of keys) assert.equal(client.getQueryState(key).isInvalidated, true);
    client.clear();
});

test('加载、失败和成功空列表分开，刷新失败时仍提示错误', () => {
    assert.equal(listState({ isLoading: true }, 0), 'loading');
    assert.equal(listState({ isError: true }, 0), 'failed');
    assert.equal(listState({ isError: true }, 2), 'failed');
    assert.equal(listState({}, 0), 'empty');
    assert.equal(listState({}, 2), 'ready');
});

test('以服务端日期为准，近 7/30 天包含当天，排除缺日之前和未来数据', () => {
    const rows = ['20240131', '20240201', '20240223', '20240224', '20240229', '20240301', '20240302'].map((date) => ({ date }));
    assert.deepEqual(recentStats(rows, '20240301', 7), rows.slice(3, 6));
    assert.deepEqual(recentStats(rows, '20240301', 30), rows.slice(1, 6));
    assert.deepEqual(recentStats(rows, undefined, 7), []);
    assert.deepEqual(recentStats([{ date: '20251226' }], '20260101', 7), [{ date: '20251226' }]);
});

test('统计保存周期仅接受后端可表示的正整数分钟', () => {
    for (const value of ['', '0', '00', '-1', '1.5', '1e3', '153722868']) assert.equal(validStatsInterval(value), false);
    for (const value of ['1', '10', '153722867']) assert.equal(validStatsInterval(value), true);
});
