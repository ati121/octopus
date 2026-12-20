export interface LogTiming {
    time: number;
    start_time_ms?: number;
    elapsed_ms?: number;
    processing: boolean;
    liveTiming?: { elapsedMs: number; observedAt: number };
}

// Anchor a server snapshot to the browser's monotonic clock as soon as it arrives.
export function observeLogTiming<T extends LogTiming>(log: T, observedAt = performance.now(), wallNow = Date.now()): T {
    if (!log.processing) return log;
    const startMs = log.start_time_ms && log.start_time_ms > 0 ? log.start_time_ms : log.time * 1000;
    const elapsedMs = log.elapsed_ms != null ? log.elapsed_ms : Math.max(0, wallNow - startMs);
    return { ...log, liveTiming: { elapsedMs, observedAt } };
}

export function liveLogElapsedMs(log: LogTiming, now: number): number | null {
    if (!log.processing) return null;
    if (log.liveTiming) {
        return Math.round(log.liveTiming.elapsedMs + Math.max(0, now - log.liveTiming.observedAt));
    }
    return 0;
}

export function formatDurationCompact(ms: number): string {
    if (ms < 1000) return `${ms}ms`;
    const seconds = ms / 1000;
    if (seconds < 10) return `${seconds.toFixed(2)}s`;
    if (seconds < 100) return `${seconds.toFixed(1)}s`;
    return `${Math.round(seconds)}s`;
}

export function videoDurationText(ms: number, minutesText: (minutes: number, seconds: number) => string): string {
    if (ms < 60_000) return formatDurationCompact(ms);
    const seconds = Math.floor(ms / 1000);
    return minutesText(Math.floor(seconds / 60), seconds % 60);
}

export function formatDurationPair(firstTokenMs: number | null, useTimeMs: number | null): string {
    const firstToken = firstTokenMs != null ? formatDurationCompact(firstTokenMs) : '--';
    const total = useTimeMs != null ? formatDurationCompact(useTimeMs) : '--';
    return `${firstToken} / ${total}`;
}

// 首字写出前显示等待时间，写出后固定首字时间并继续推进总耗时。
export function durationPairText(ftutMs: number, liveMs: number | null, useTimeMs: number): string {
    const firstTokenMs = ftutMs > 0 ? ftutMs : null;
    if (liveMs != null) {
        if (firstTokenMs == null) {
            return formatDurationPair(liveMs, null);
        }
        return formatDurationPair(firstTokenMs, Math.max(firstTokenMs, liveMs));
    }
    return formatDurationPair(firstTokenMs, useTimeMs);
}

const MAX_OUTPUT_TOKENS_PER_SECOND = 10_000;

function getOutputSpeed(
    outputTokens: number,
    firstTokenMs: number,
    totalMs: number,
): { tokensPerSecond: number; lowerBound: boolean } | null {
    if (!Number.isFinite(outputTokens) || outputTokens <= 0) return null;
    if (!Number.isFinite(firstTokenMs) || firstTokenMs < 0) return null;
    if (!Number.isFinite(totalMs) || totalMs <= 0 || firstTokenMs > totalMs) return null;

    // 参照 Magpie，短时间内集中返回的内容可能在等待首字时就已生成。
    const generationMs = totalMs - firstTokenMs;
    const likelyBuffered = generationMs < 1000 && firstTokenMs > 4 * generationMs;
    if (firstTokenMs > 0 && generationMs >= 100 && !likelyBuffered) {
        const tokensPerSecond = outputTokens * 1000 / generationMs;
        if (tokensPerSecond <= MAX_OUTPUT_TOKENS_PER_SECOND) {
            return { tokensPerSecond, lowerBound: false };
        }
    }

    // 非流式或生成时间不可靠时，把首字等待计入总耗时，给出速度下限。
    if (outputTokens < 1000 || totalMs < 1000) return null;
    const tokensPerSecond = outputTokens * 1000 / totalMs;
    if (tokensPerSecond > MAX_OUTPUT_TOKENS_PER_SECOND) return null;
    return { tokensPerSecond, lowerBound: true };
}

export function outputSpeedTokensPerSecond(
    outputTokens: number,
    firstTokenMs: number,
    totalMs: number,
): number | null {
    return getOutputSpeed(outputTokens, firstTokenMs, totalMs)?.tokensPerSecond ?? null;
}

export function formatOutputSpeed(
    outputTokens: number,
    firstTokenMs: number,
    totalMs: number,
): string | null {
    const speed = getOutputSpeed(outputTokens, firstTokenMs, totalMs);
    if (speed == null) return null;
    if (speed.lowerBound) return `≥${Math.floor(speed.tokensPerSecond)} tok/s`;
    return `${Math.round(speed.tokensPerSecond)} tok/s`;
}
