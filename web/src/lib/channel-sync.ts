export type ChannelSyncResult = { succeeded: number; failed: number };

export function syncOutcome(result?: ChannelSyncResult | null) {
    // 旧版接口成功时没有统计字段。
    if (result?.failed) return result.succeeded ? 'partial' : 'failed';
    return result?.succeeded === 0 ? 'empty' : 'success';
}

export const channelSyncQueries = [
    ['channels', 'last-sync-time'], ['channels', 'list'], ['models', 'channel'],
    ['groups', 'list'], ['groups', 'auto-group', 'config'],
] as const;
