'use client';

import { memo, useCallback, useEffect, useId, useMemo, useState, type ComponentType } from 'react';
import { Clock, Zap, Gauge, AlertCircle, ArrowDownToLine, ArrowUpFromLine, ArrowRight, ArrowDown, Send, MessageSquare, Loader2, RotateCw, ChevronDown, ChevronUp, Pin, CircleOff, Link, ShieldCheck, ShieldAlert } from 'lucide-react';
import { useTranslations } from 'next-intl';
import { motion, AnimatePresence } from 'motion/react';
import { durationPairText, formatDurationCompact, formatOutputSpeed, liveLogElapsedMs, videoDurationText } from '@/lib/log-duration';
import { LogContent } from './LogContent';
import { UpstreamHTTPDetails, UpstreamHTTPPreview } from './UpstreamHTTPDetails';
import { getLogDetail, type RelayLog, type RelayLogWSMode, type RelayLogWSExecMode, type RelayLogWSRecovery, type ChannelAttempt, type AttemptStatus, type LogSiteActionTarget as ApiLogSiteActionTarget, type LogSiteActionTargets as ApiLogSiteActionTargets } from '@/api/endpoints/log';
import { getModelIcon } from '@/lib/model-icons';
import { ClientAgentIcon, getClientAgentLabel } from './ClientAgentIcon';
import { Badge } from '@/components/ui/badge';
import { HoverCard, HoverCardContent, HoverCardTrigger } from '@/components/ui/hover-card';
import { cn, formatTokens } from '@/lib/utils';
import { CopyIconButton } from '@/components/common/CopyButton';
import {
    AlertDialog,
    AlertDialogAction,
    AlertDialogCancel,
    AlertDialogContent,
    AlertDialogDescription,
    AlertDialogFooter,
    AlertDialogHeader,
    AlertDialogTitle,
} from '@/components/ui/alert-dialog';
import {
    MorphingDialog,
    MorphingDialogTrigger,
    MorphingDialogContainer,
    MorphingDialogContent,
    MorphingDialogClose,
    MorphingDialogTitle,
    MorphingDialogDescription,
    useMorphingDialog,
} from '@/components/ui/morphing-dialog';
import { Tooltip, TooltipContent, TooltipTrigger, TooltipProvider } from '@/components/animate-ui/components/animate/tooltip';
import { useGlobalTooltip } from '@/components/animate-ui/primitives/animate/tooltip';
import { useIsMobile } from '@/hooks/use-mobile';
import { toast } from '@/components/common/Toast';
import { useUpdateSiteChannelModelDisabled } from '@/api/endpoints/site-channel';

export type LogSiteActionTarget = ApiLogSiteActionTarget;
export type LogSiteActionTargets = ApiLogSiteActionTargets;

function formatTime(timestamp: number): string {
    const date = new Date(timestamp * 1000);
    return date.toLocaleString('zh-CN', {
        month: '2-digit',
        day: '2-digit',
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
    });
}

function formatDuration(ms: number): string {
    if (ms < 1000) return `${ms}ms`;
    return `${(ms / 1000).toFixed(2)}s`;
}

// useLiveProcessingMs 在请求进行中每 500ms 刷新一次；进入处理中后异步立即校准一次，避免首帧显示停住。
// 用服务端已耗时加本地单调时钟推进，避免主机时钟差和进度事件重置计时。
function useLiveProcessingMs(log: RelayLog): number | null {
    const [now, setNow] = useState(() => performance.now());
    const processing = log.processing;
    useEffect(() => {
        if (!processing) return;
        const update = () => {
            setNow(performance.now());
        };
        const immediate = window.setTimeout(update, 0);
        const timer = window.setInterval(update, 500);
        return () => {
            window.clearTimeout(immediate);
            window.clearInterval(timer);
        };
    }, [processing]);
    return liveLogElapsedMs(log, now);
}

function ProcessingBadge({ log }: { log: RelayLog }) {
    const t = useTranslations('log.card');
    const video = log.video;
    return (
        <Badge variant="secondary" className="shrink-0 gap-1 px-1.5 py-0 text-xs bg-amber-500/15 text-amber-700 dark:text-amber-300">
            <Loader2 className="size-3 animate-spin" />
            {video ? t(`video.${video.status}`) : t('processing')}
            {video?.progress ? <span className="tabular-nums">{video.progress}%</span> : null}
        </Badge>
    );
}

function VideoTiming({ log, liveMs }: { log: RelayLog; liveMs: number | null }) {
    const t = useTranslations('log.card.video');
    const video = log.video;
    if (!video) return null;
    const completed = video.status === 'completed';
    const duration = videoDurationText(liveMs ?? log.use_time, (minutes, seconds) => t('minutes', { minutes, seconds }));
    return (
        <div className="col-span-full lg:col-span-4 flex flex-wrap items-center gap-x-4 gap-y-1 tabular-nums">
            {!log.processing && (
                <Badge variant="secondary" className={cn('px-1.5 py-0 text-xs', completed
                    ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                    : 'bg-destructive/10 text-destructive')}>
                    {t(video.status)}
                </Badge>
            )}
            <span className="inline-flex items-center gap-1.5 whitespace-nowrap">
                <Zap className={cn('size-3.5 text-amber-500', log.processing && 'animate-pulse')} />
                {completed ? t('duration') : t('elapsed')}
                <span className="font-medium text-card-foreground">{video.estimated ? '≈' : ''}{duration}</span>
            </span>
            <span className="whitespace-nowrap">{t('submission')} {formatDurationCompact(video.submission_ms)}</span>
        </div>
    );
}

function sanitizeErrorMessage(raw: string | undefined | null): string {
    if (!raw) return '';
    let text = raw.replace(/^upstream error:\s*(\d+):\s*/i, (_m, code) => `[HTTP ${code}] `);
    if (/<\/?(html|body|head|title|div|p|h[1-6]|br|script|style)[\s>]/i.test(text)) {
        const titleMatch = text.match(/<title[^>]*>([\s\S]*?)<\/title>/i);
        const h1Match = text.match(/<h1[^>]*>([\s\S]*?)<\/h1>/i);
        const summarySource = titleMatch?.[1] || h1Match?.[1] || '';
        const summary = summarySource
            ? summarySource.replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim()
            : '(HTML response)';
        const stripped = text
            .replace(/<script[\s\S]*?<\/script>/gi, ' ')
            .replace(/<style[\s\S]*?<\/style>/gi, ' ')
            .replace(/<[^>]+>/g, ' ')
            .replace(/&nbsp;/gi, ' ')
            .replace(/&amp;/gi, '&')
            .replace(/&lt;/gi, '<')
            .replace(/&gt;/gi, '>')
            .replace(/&quot;/gi, '"')
            .replace(/\s+/g, ' ')
            .trim();
        const detail = stripped.length > 500 ? `${stripped.slice(0, 500)}…` : stripped;
        text = summary && detail && detail !== summary ? `${summary} — ${detail}` : (summary || detail || '(HTML response)');
    }
    return text;
}

interface MergedAttempt extends ChannelAttempt {
    repeat: number;
    lastAttemptNum: number;
    totalDuration: number;
}

function mergeAdjacentAttempts(attempts: ChannelAttempt[]): MergedAttempt[] {
    const out: MergedAttempt[] = [];
    for (const a of attempts) {
        const last = out[out.length - 1];
        if (
            last
            && last.channel_id === a.channel_id
            && last.channel_key_id === a.channel_key_id
            && last.model_name === a.model_name
            && last.protocol === a.protocol
            && last.status === a.status
            && (last.msg ?? '') === (a.msg ?? '')
        ) {
            last.repeat += 1;
            last.lastAttemptNum = a.attempt_num;
            last.totalDuration += a.duration;
            continue;
        }
        out.push({
            ...a,
            repeat: 1,
            lastAttemptNum: a.attempt_num,
            totalDuration: a.duration,
        });
    }
    return out;
}

function makeDisableTargetKey(target: LogSiteActionTarget | null | undefined) {
    if (!target) return '';
    return `${target.site_id}\u0000${target.account_id}\u0000${target.group_key}\u0000${target.model_name}`;
}

function formatCompactTokenCount(value: number): string {
    const token = formatTokens(value).formatted;
    return `${token.value}${token.unit}`;
}

function OutputSpeedBadge({ speed }: { speed: string | null }) {
    if (!speed) return null;

    return (
        <span
            className="ml-1 inline-flex shrink-0 items-center gap-1 rounded-md border border-emerald-500/25 bg-emerald-500/10 px-1.5 py-0.5 text-[11px] font-medium tabular-nums text-emerald-600 dark:text-emerald-400"
            aria-label={speed}
        >
            <Gauge className="size-3 shrink-0" />
            {speed}
        </span>
    );
}

function RequestClientBadge({ apiKeyName, clientIcon }: { apiKeyName: string; clientIcon?: string }) {
    const { hideImmediate } = useGlobalTooltip();
    const clientLabel = getClientAgentLabel(clientIcon);
    const tooltipLabel = clientLabel && apiKeyName
        ? `${clientLabel} · ${apiKeyName}`
        : clientLabel || apiKeyName;
    if (!tooltipLabel) return <ClientAgentIcon client={clientIcon} />;

    return (
        <Tooltip>
            <TooltipTrigger asChild>
                <span role="img" tabIndex={0} aria-label={tooltipLabel} onClick={hideImmediate} className="inline-flex w-fit cursor-help items-center">
                    <ClientAgentIcon client={clientIcon} />
                </span>
            </TooltipTrigger>
            <TooltipContent>{tooltipLabel}</TooltipContent>
        </Tooltip>
    );
}

function NetworkSignalBadge({ score, attempts }: { score: 1 | 3 | 5; attempts?: ChannelAttempt[] }) {
    const t = useTranslations('log.card.network');
    const http = useTranslations('log.card.http');
    const channel = useTranslations('channel.form');
    const { hideImmediate } = useGlobalTooltip();
    const isMobile = useIsMobile();
    const id = useId();
    const tone = score === 5 ? 'text-emerald-500' : score === 3 ? 'text-amber-500' : 'text-red-500';
    const statusLabel = score === 5 ? t('good') : score === 3 ? t('degraded') : t('poor');
    // Both markers refer to the same final attempt. Missing traces are not new connections.
    const trace = attempts?.findLast(a => a.status !== 'skipped' && a.status !== 'circuit_break')?.http;
    const fresh = trace?.reused === false;
    const index = trace?.line_index;
    const backup = index != null && index > 0 ? index : null;
    const labels = [statusLabel, fresh && http('fresh'), backup && channel('backup', { index: backup })];

    return (
        <HoverCard openDelay={0} closeDelay={0}>
            <HoverCardTrigger asChild onPointerEnter={hideImmediate} onFocus={hideImmediate}>
                <span
                    role="img"
                    tabIndex={0}
                    aria-label={`${t('label')}: ${labels.filter(Boolean).join(' · ')}`}
                    aria-describedby={id}
                    className={cn(
                        '-my-0.5 inline-flex h-5 shrink-0 cursor-help items-center gap-1 rounded-sm pl-2',
                        !fresh && !backup && 'pr-1',
                        fresh && backup && '@max-[112px]:gap-0.5 @max-[112px]:pl-0',
                        tone,
                    )}
                >
                    <svg width="16" height="12" viewBox="0 0 16 12" aria-hidden="true">
                        {[3, 5, 7, 9.5, 12].map((height, index) => (
                            <rect key={height} x={index * 3.4} y={12 - height} width="2.4" height={height} rx="0.7"
                                className={index < score ? 'fill-current' : 'fill-muted-foreground/25'} />
                        ))}
                    </svg>
                    {fresh && (
                        <span className="inline-flex h-4 min-w-4 items-center justify-center whitespace-nowrap rounded-md border border-sky-500/30 bg-sky-500/10 px-0.5 text-[10px] font-semibold leading-none text-sky-700 dark:text-sky-300">
                            {t('freshShort')}
                        </span>
                    )}
                    {backup && (
                        <span className="inline-flex h-4 items-center whitespace-nowrap rounded-md border border-orange-500/30 bg-orange-500/10 px-1 text-[10px] font-semibold leading-none text-orange-700 dark:text-orange-300 @max-[112px]:px-0.5">
                            {t('backupShort', { index: backup })}
                        </span>
                    )}
                </span>
            </HoverCardTrigger>
            <HoverCardContent
                id={id} role="tooltip" side={isMobile ? 'top' : 'right'} sideOffset={0} collisionPadding={8} hideWhenDetached
                onClick={(event) => event.stopPropagation()}
                className="animate-none! w-80 max-w-[calc(100vw-1rem)] max-h-(--radix-hover-card-content-available-height) overflow-y-auto overscroll-contain rounded-xl px-4 py-3 text-xs tabular-nums shadow-lg"
            >
                <NetworkPreview attempts={attempts} statusLabel={statusLabel} tone={tone} />
            </HoverCardContent>
        </HoverCard>
    );
}

function NetworkPreview({ attempts, statusLabel, tone }: { attempts?: ChannelAttempt[]; statusLabel: string; tone: string }) {
    const t = useTranslations('log.card');
    const traces = attempts?.flatMap(attempt => attempt.http ? [{ attempt, info: attempt.http }] : []) ?? [];
    return (
        <div className="space-y-2">
            <div className="flex items-center gap-2">
                <span className={cn('size-2 rounded-full bg-current', tone)} />
                <span className="text-sm font-semibold">{statusLabel}</span>
                <span className="ml-auto text-muted-foreground">
                    {traces.length > 1 ? t('network.attempts', { count: traces.length }) : traces[0]?.info.protocol}
                </span>
            </div>
            {!traces.length && <p className="text-muted-foreground">{t('network.openDetail')}</p>}
            {traces.map(({ attempt, info }) => (
                <div key={attempt.attempt_num} className="space-y-2">
                    {traces.length > 1 && (
                        <div className="flex items-center gap-2 border-t pt-2 font-medium">
                            <span className={cn('shrink-0', attempt.status === 'failed' && 'text-destructive')}>
                                {getAttemptStatusMeta(attempt.status, t).label}
                            </span>
                            <span className="truncate">#{attempt.attempt_num} {formatLogChannelLabel(attempt.channel_name, attempt.protocol)}</span>
                            <span className="ml-auto shrink-0 text-muted-foreground">{info.protocol && `${info.protocol} · `}{formatDuration(attempt.duration)}</span>
                        </div>
                    )}
                    <UpstreamHTTPPreview info={info} />
                </div>
            ))}
        </div>
    );
}

function hasCacheTokens(log: RelayLog) {
    return (log.cache_read_tokens != null && log.cache_read_tokens > 0)
        || (log.cache_write_tokens != null && log.cache_write_tokens > 0);
}

const LOG_PROTOCOL_ALIASES: Record<string, string> = {
    chat: 'Chat',
    openaichat: 'Chat',
    chatcompletion: 'Chat',
    chatcompletions: 'Chat',
    response: 'Response',
    responses: 'Response',
    openairesponse: 'Response',
    anthropic: 'Anthropic',
    messages: 'Anthropic',
    gemini: 'Gemini',
    volcengine: 'Volcengine',
    embedding: 'Embedding',
    openaiembedding: 'Embedding',
    rerank: 'Rerank',
    systemone: 'SystemOne',
    decisions: 'Decisions',
    codex: 'Codex',
    unsupported: 'Unsupported',
};

const LOG_PROTOCOLS = Object.values(LOG_PROTOCOL_ALIASES).filter((value, index, values) => values.indexOf(value) === index);

function normalizeLogProtocol(value: string | undefined | null): string {
    const trimmed = value?.trim() ?? '';
    if (!trimmed) return '';
    const key = trimmed.toLowerCase().replace(/[\s_-]+/g, '');
    return LOG_PROTOCOL_ALIASES[key] ?? trimmed;
}

function inferLegacyLogChannel(channelName: string, expectedProtocol?: string): { baseName: string; protocol: string } {
    const raw = channelName.trim();
    if (!raw) return { baseName: '', protocol: '' };

    const protocols = expectedProtocol
        ? [expectedProtocol, ...LOG_PROTOCOLS.filter((protocol) => protocol !== expectedProtocol)]
        : LOG_PROTOCOLS;
    for (const protocol of protocols) {
        const suffix = `-${protocol}`;
        if (!raw.toLowerCase().endsWith(suffix.toLowerCase())) continue;
        const withoutSuffix = raw.slice(0, -suffix.length).trim();
        const segments = withoutSuffix.split('/').filter(Boolean);
        // 站点投影渠道格式为「站点/账号/分组-协议」，日志只保留站点名。
        const baseName = segments.length >= 3 ? segments[0] : withoutSuffix;
        return { baseName: baseName || raw, protocol };
    }

    return { baseName: raw, protocol: '' };
}

/**
 * 统一日志渠道标签：只显示「渠道名/协议」。
 * 新日志优先使用后端 protocol；旧的站点投影日志仍从名称末尾兼容解析。
 */
function formatLogChannelLabel(channelName: string, protocol?: string | null): string {
    const explicitProtocol = normalizeLogProtocol(protocol);
    const inferred = inferLegacyLogChannel(channelName, explicitProtocol || undefined);
    const resolvedProtocol = explicitProtocol || inferred.protocol;
    const baseName = inferred.baseName;
    if (!baseName) return resolvedProtocol;
    return resolvedProtocol ? `${baseName}/${resolvedProtocol}` : baseName;
}

function getHeadlineInputTokens(log: RelayLog) {
    if (!hasCacheTokens(log)) return log.input_tokens;
    const cacheRead = Math.max(0, log.cache_read_tokens ?? 0);
    // 后端已把各协议（含 Anthropic）的 input_tokens 归一化为总输入：
    // cache_read 与 cache_write 都包含在内，减去命中即得新输入，写入无需再加。
    // 数值兜底：input < cache_read 的异常日志不强行相减，避免归零。
    return log.input_tokens >= cacheRead
        ? Math.max(0, log.input_tokens - cacheRead)
        : log.input_tokens;
}

function getCacheHitRate(log: RelayLog) {
    const cacheRead = Math.max(0, log.cache_read_tokens ?? 0);
    // Headline input excludes cache reads across protocols; add them back for the total-input denominator.
    const totalInput = getHeadlineInputTokens(log) + cacheRead;
    return totalInput > 0 ? Math.min(100, (cacheRead / totalInput) * 100) : 0;
}

function getWSBadgeMeta(mode: RelayLogWSMode | null | undefined, usedWS: boolean | undefined, t: ReturnType<typeof useTranslations<'log.card'>>) {
    if (!usedWS && !mode) return null;

    switch (mode) {
        case 'continuation':
            return {
                label: t('wsContinuation'),
                className: 'bg-emerald-500/10 text-emerald-600 dark:text-emerald-400',
                description: t('wsContinuationHint'),
            };
        case 'replay':
            return {
                label: t('wsReplay'),
                className: 'bg-amber-500/10 text-amber-700 dark:text-amber-300',
                description: t('wsReplayHint'),
            };
        case 'fresh':
        default:
            return {
                label: t('ws'),
                className: 'bg-cyan-500/10 text-cyan-600 dark:text-cyan-400',
                description: t('wsFreshHint'),
            };
    }
}

function getWSExecBadgeMeta(mode: RelayLogWSExecMode | null | undefined, t: ReturnType<typeof useTranslations<'log.card'>>) {
    switch (mode) {
        case 'passthrough':
            return {
                label: t('wsPassthrough'),
                className: 'bg-violet-500/10 text-violet-700 dark:text-violet-300',
                description: t('wsPassthroughHint'),
            };
        case 'transform':
            return {
                label: t('wsTransform'),
                className: 'bg-indigo-500/10 text-indigo-700 dark:text-indigo-300',
                description: t('wsTransformHint'),
            };
        default:
            return null;
    }
}

function getWSRecoveryBadgeMeta(recovery: RelayLogWSRecovery | null | undefined, t: ReturnType<typeof useTranslations<'log.card'>>) {
    switch (recovery) {
        case 'reconnect':
            return {
                label: t('wsReconnect'),
                className: 'bg-sky-500/10 text-sky-700 dark:text-sky-300',
                description: t('wsReconnectHint'),
            };
        case 'replay':
            return {
                label: t('wsReplayRecovery'),
                className: 'bg-amber-500/10 text-amber-700 dark:text-amber-300',
                description: t('wsReplayRecoveryHint'),
            };
        case 'downgrade':
            return {
                label: t('wsDowngrade'),
                className: 'bg-slate-500/10 text-slate-700 dark:text-slate-300',
                description: t('wsDowngradeHint'),
            };
        default:
            return null;
    }
}

function getAttemptStatusMeta(status: AttemptStatus, t: ReturnType<typeof useTranslations<'log.card'>>) {
    switch (status) {
        case 'success':
            return {
                label: t('success'),
                badgeClassName: 'bg-primary/15 text-primary',
                containerClassName: 'bg-primary/5 border-primary/20 hover:bg-primary/10',
                messageClassName: 'text-primary/90 border-primary/30',
            };
        case 'skipped':
            return {
                label: t('skipped'),
                badgeClassName: 'bg-muted text-muted-foreground',
                containerClassName: 'bg-muted/40 border-border/60 hover:bg-muted/60',
                messageClassName: 'text-muted-foreground border-border/50',
            };
        case 'canceled':
            return {
                label: `499 · ${t('clientCanceled')}`,
                badgeClassName: 'bg-muted text-muted-foreground',
                containerClassName: 'bg-muted/40 border-border/60 hover:bg-muted/60',
                messageClassName: 'text-muted-foreground border-border/50',
            };
        case 'circuit_break':
            return {
                label: t('circuitBreak'),
                badgeClassName: 'bg-amber-500/15 text-amber-700 dark:text-amber-300',
                containerClassName: 'bg-amber-500/5 border-amber-500/20 hover:bg-amber-500/10',
                messageClassName: 'text-amber-700 dark:text-amber-300 border-amber-500/30',
            };
        case 'failed':
        default:
            return {
                label: t('failed'),
                badgeClassName: 'bg-destructive/15 text-destructive',
                containerClassName: 'bg-destructive/5 border-destructive/20 hover:bg-destructive/10',
                messageClassName: 'text-destructive/90 border-destructive/30',
            };
    }
}

interface RetryBadgeWithTooltipProps {
    channelName: string;
    brandColor: string;
    attempts: ChannelAttempt[];
}

function RetryBadgeWithTooltip({ channelName, brandColor, attempts }: RetryBadgeWithTooltipProps) {
    const t = useTranslations('log.card');
    const merged = useMemo(() => mergeAdjacentAttempts(attempts), [attempts]);

    return (
        <Tooltip>
            <TooltipTrigger asChild>
                <Badge
                    variant="secondary"
                    className="shrink-0 text-xs px-1.5 py-0 cursor-help"
                    style={{ backgroundColor: `${brandColor}15`, color: brandColor }}
                >
                    <RotateCw className="size-3 mr-1 opacity-80" />
                    {channelName}
                </Badge>
            </TooltipTrigger>
            <TooltipContent className="border bg-card p-2 min-w-[280px] shadow-sm rounded-3xl flex flex-col gap-1">
                {merged.map((attempt, idx) => {
                    const statusMeta = getAttemptStatusMeta(attempt.status, t);

                    return (
                        <div key={idx} className="flex flex-col w-full">
                            <div className="flex items-center gap-2 rounded-md px-2 py-1.5 hover:bg-muted/50 transition-colors">
                                <Badge
                                    className={cn(
                                        'h-5 shrink-0 px-1.5 text-[10px] font-bold uppercase shadow-none border-0',
                                        statusMeta.badgeClassName,
                                    )}
                                >
                                    {statusMeta.label}
                                </Badge>
                                <div className="flex min-w-0 flex-col flex-1">
                                    <span className="truncate text-xs font-semibold text-foreground">
                                        {formatLogChannelLabel(attempt.channel_name, attempt.protocol)}
                                    </span>
                                    <span className="text-[10px] text-muted-foreground">
                                        {attempt.model_name} • {formatDuration(attempt.totalDuration)}
                                    </span>
                                </div>
                                {attempt.repeat > 1 ? (
                                    <Badge variant="outline" className="shrink-0 h-5 px-1.5 text-[10px] font-semibold tabular-nums">
                                        ×{attempt.repeat}
                                    </Badge>
                                ) : null}
                            </div>
                            {idx < merged.length - 1 ? (
                                <div className="flex justify-center py-0.5">
                                    <ArrowDown className="size-3 text-muted-foreground/30" />
                                </div>
                            ) : null}
                        </div>
                    );
                })}
            </TooltipContent>
        </Tooltip>
    );
}

function RedactionBadge({ log }: { log: RelayLog }) {
    const t = useTranslations('log.card');
    const r = log.redaction;
    if (!r) return null;
    const masked = r.masked_count ?? 0;
    const restored = r.restored_count ?? 0;
    const warned = r.warned_count ?? 0;
    if (!r.blocked && masked === 0 && restored === 0 && warned === 0) return null;

    if (r.blocked) {
        return (
            <Tooltip>
                <TooltipTrigger asChild>
                    <Badge
                        variant="secondary"
                        className="shrink-0 gap-1 px-1.5 py-0 text-xs bg-destructive/15 text-destructive"
                    >
                        <ShieldAlert className="size-3.5 shrink-0" />
                        {t('redactionBlocked')}
                    </Badge>
                </TooltipTrigger>
                <TooltipContent>{t('redactionBlockedTooltip', { count: masked })}</TooltipContent>
            </Tooltip>
        );
    }

    const label = masked > 0
        ? (restored > 0 ? t('redactionMaskedRestored', { masked, restored }) : t('redactionMasked', { count: masked }))
        : t('redactionWarned', { count: warned });

    return (
        <Tooltip>
            <TooltipTrigger asChild>
                <Badge
                    variant="secondary"
                    className={cn(
                        'shrink-0 gap-1 px-1.5 py-0 text-xs',
                        masked > 0
                            ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                            : 'bg-amber-500/15 text-amber-700 dark:text-amber-300',
                    )}
                >
                    <ShieldCheck className="size-3.5 shrink-0" />
                    {label}
                </Badge>
            </TooltipTrigger>
            <TooltipContent>
                {t('redactionTooltip', { masked, restored, warned, unresolved: r.unresolved_count ?? 0 })}
            </TooltipContent>
        </Tooltip>
    );
}

function WSModeBadge({ log }: { log: RelayLog }) {
    const t = useTranslations('log.card');
    const modeMeta = getWSBadgeMeta(log.ws_mode, log.used_ws, t);
    const execMeta = getWSExecBadgeMeta(log.ws_exec_mode, t);
    const recoveryMeta = getWSRecoveryBadgeMeta(log.ws_recovery, t);

    if (!modeMeta && !execMeta && !recoveryMeta) return null;

    return (
        <div className="flex items-center gap-1.5 shrink-0">
            {modeMeta ? (
                <Tooltip>
                    <TooltipTrigger asChild>
                        <Badge
                            variant="secondary"
                            className={cn('shrink-0 gap-1 px-1.5 py-0 text-xs', modeMeta.className)}
                        >
                            <Link className="size-3.5 shrink-0" />
                            {modeMeta.label}
                        </Badge>
                    </TooltipTrigger>
                    <TooltipContent>{modeMeta.description}</TooltipContent>
                </Tooltip>
            ) : null}
            {execMeta ? (
                <Tooltip>
                    <TooltipTrigger asChild>
                        <Badge
                            variant="secondary"
                            className={cn('shrink-0 gap-1 px-1.5 py-0 text-xs', execMeta.className)}
                        >
                            <Link className="size-3.5 shrink-0" />
                            {execMeta.label}
                        </Badge>
                    </TooltipTrigger>
                    <TooltipContent>{execMeta.description}</TooltipContent>
                </Tooltip>
            ) : null}
            {recoveryMeta ? (
                <Tooltip>
                    <TooltipTrigger asChild>
                        <Badge
                            variant="secondary"
                            className={cn('shrink-0 gap-1 px-1.5 py-0 text-xs', recoveryMeta.className)}
                        >
                            <RotateCw className="size-3.5 shrink-0" />
                            {recoveryMeta.label}
                        </Badge>
                    </TooltipTrigger>
                    <TooltipContent>{recoveryMeta.description}</TooltipContent>
                </Tooltip>
            ) : null}
        </div>
    );
}

function AttemptDisableButton({
    target,
    pending,
    onDisable,
}: {
    target: LogSiteActionTarget | null;
    pending: boolean;
    onDisable: (target: LogSiteActionTarget) => void;
}) {
    const t = useTranslations('log.card');

    if (!target?.can_disable_model) return null;

    const tooltipLabel = target.model_disabled
        ? t('disabled')
        : pending
            ? t('disabling')
            : t('disableModel');

    return (
        <Tooltip>
            <TooltipTrigger asChild>
                <button
                    type="button"
                    disabled={pending || target.model_disabled}
                    onClick={() => onDisable(target)}
                    className={cn(
                        'inline-flex size-7 items-center justify-center rounded-lg transition disabled:cursor-not-allowed disabled:opacity-60',
                        target.model_disabled
                            ? 'text-destructive hover:bg-destructive/10'
                            : 'text-muted-foreground hover:bg-destructive/10 hover:text-destructive',
                    )}
                >
                    {pending ? (
                        <Loader2 className="size-4 animate-spin" />
                    ) : (
                        <CircleOff className="size-4" />
                    )}
                </button>
            </TooltipTrigger>
            <TooltipContent>{tooltipLabel}</TooltipContent>
        </Tooltip>
    );
}

const DETAIL_LOG_CACHE_MAX = 40;
const DETAIL_CONTENT_REVEAL_DELAY_MS = 220;
const detailLogCache = new Map<number, { item: RelayLog; processing: boolean }>();

function getCachedLogDetail(id: number, processing: boolean): RelayLog | null {
    const entry = detailLogCache.get(id);
    if (!entry || entry.processing !== processing) return null;
    detailLogCache.delete(id);
    detailLogCache.set(id, entry);
    return entry.item;
}

function setCachedLogDetail(id: number, processing: boolean, item: RelayLog) {
    if (detailLogCache.has(id)) {
        detailLogCache.delete(id);
    } else if (detailLogCache.size >= DETAIL_LOG_CACHE_MAX) {
        const oldestKey = detailLogCache.keys().next().value;
        if (oldestKey !== undefined) detailLogCache.delete(oldestKey);
    }
    detailLogCache.set(id, { item, processing });
}

interface LogDetailDialogProps {
    log: RelayLog;
    ModelAvatar: ComponentType<{ size: number }>;
    brandColor: string;
    displayActualModelName: string;
    requestAPIKeyName: string;
    liveElapsedMs: number | null;
    outputSpeed: string | null;
    hasError: boolean;
    hasAttempts: boolean;
    hasMultipleAttempts: boolean;
    showDiagnosticPanel: boolean;
    diagnosticTitle: string;
    DiagnosticIcon: ComponentType<{ className?: string }>;
    attemptTargets: Array<LogSiteActionTarget | null>;
    legacyErrorTarget: LogSiteActionTarget | null;
    isDisablePending: (target: LogSiteActionTarget | null) => boolean;
    onOpenDisableDialog: (target: LogSiteActionTarget) => void;
}

function LogDetailDialog({
    log,
    ModelAvatar,
    brandColor,
    displayActualModelName,
    requestAPIKeyName,
    liveElapsedMs,
    outputSpeed,
    hasError,
    hasAttempts,
    hasMultipleAttempts,
    showDiagnosticPanel,
    diagnosticTitle,
    DiagnosticIcon,
    attemptTargets,
    legacyErrorTarget,
    isDisablePending,
    onOpenDisableDialog,
}: LogDetailDialogProps) {
    const t = useTranslations('log.card');
    const { isOpen } = useMorphingDialog();
    const [isDiagnosticExpanded, setIsDiagnosticExpanded] = useState(false);
    const [animationSettled, setAnimationSettled] = useState(false);
    const [detailState, setDetailState] = useState<{ item: RelayLog | null; loading: boolean }>(() => {
        const cached = getCachedLogDetail(log.id, log.processing);
        return { item: cached, loading: !cached };
    });

    const handleLayoutAnimationComplete = useCallback(() => {
        setAnimationSettled(true);
    }, []);

    useEffect(() => {
        // 放大变形接近完成时立即展示正文，避免弹簧尾段微小收敛拖慢呈现。
        const timer = window.setTimeout(() => {
            setAnimationSettled(true);
        }, DETAIL_CONTENT_REVEAL_DELAY_MS);
        return () => {
            window.clearTimeout(timer);
        };
    }, []);

    useEffect(() => {
        if (getCachedLogDetail(log.id, log.processing)) return;
        let cancelled = false;
        getLogDetail(log.id)
            .then((item) => {
                setCachedLogDetail(log.id, log.processing, item);
                if (!cancelled) setDetailState({ item, loading: false });
            })
            .catch((error) => {
                if (!cancelled) {
                    setDetailState((prev) => ({ ...prev, loading: false }));
                    toast.error(error instanceof Error ? error.message : 'Failed to load log detail');
                }
            });
        return () => {
            cancelled = true;
        };
    }, [log.id, log.processing]);

    const detailLog = detailState.item;
    const detailLoading = detailState.loading;
    const displayLog = detailLog ? {
        ...detailLog,
        ...log,
        request_content: detailLog.request_content,
        request_preview: detailLog.request_preview ?? log.request_preview,
        request_preview_gap: detailLog.request_preview == null ? log.request_preview_gap : detailLog.request_preview_gap,
        response_content: detailLog.response_content,
        redaction: detailLog.redaction ?? log.redaction,
    } : log;

    // 仅在弹窗展开到位且尚未开始关闭时渲染长正文，让放大和缩回变形只缩放轻盈框体。
    const showContent = isOpen && animationSettled;

    return (
        <MorphingDialogContent
            onLayoutAnimationComplete={handleLayoutAnimationComplete}
            className="relative w-[calc(100vw-2rem)] md:w-[80vw] bg-card text-card-foreground px-6 py-4 rounded-3xl h-[calc(100vh-2rem)] flex flex-col overflow-hidden"
        >
            <MorphingDialogClose className="top-4 right-5 text-muted-foreground hover:text-foreground transition-colors" />
            <MorphingDialogTitle disableLayoutAnimation className="mb-3 flex min-w-0 items-start gap-3 pr-14 text-sm md:pr-16">
                <div className="flex min-w-0 flex-1 items-center gap-2">
                    <ModelAvatar size={28} />
                    <span className="font-semibold text-card-foreground truncate">{log.request_model_name}</span>
                    <ArrowRight className="size-3.5 shrink-0 text-muted-foreground/50" />
                    {log.processing ? (
                        <ProcessingBadge log={log} />
                    ) : hasMultipleAttempts ? (
                        <RetryBadgeWithTooltip
                            channelName={formatLogChannelLabel(log.channel_name, log.protocol)}
                            brandColor={brandColor}
                            attempts={log.attempts!}
                        />
                    ) : (
                        <Badge
                            variant="secondary"
                            className="shrink-0 text-xs px-1.5 py-0"
                            style={{ backgroundColor: `${brandColor}15`, color: brandColor }}
                        >
                            {formatLogChannelLabel(log.channel_name, log.protocol)}
                        </Badge>
                    )}
                    <span className="text-muted-foreground truncate">{displayActualModelName}</span>
                    {log.attempts?.some((attempt) => attempt.sticky) ? (
                        <Pin className="size-3.5 shrink-0 text-amber-500" />
                    ) : null}
                </div>
                <div className="flex items-center gap-1.5 shrink-0">
                    <RedactionBadge log={displayLog} />
                    <WSModeBadge log={log} />
                </div>
            </MorphingDialogTitle>

            <MorphingDialogDescription className="flex-1 min-h-0" disableLayoutAnimation>
                <div className="flex flex-col min-h-0 h-full gap-4">
                    {displayLog.redaction && (displayLog.redaction.hits?.length || displayLog.redaction.blocked || (displayLog.redaction.masked_count ?? 0) > 0 || (displayLog.redaction.warned_count ?? 0) > 0) ? (
                        <div className="rounded-2xl border border-emerald-500/20 bg-emerald-500/5 px-3.5 py-2.5 text-xs flex flex-wrap items-center gap-2 shrink-0">
                            <span className="inline-flex items-center gap-1.5 font-medium text-emerald-700 dark:text-emerald-300">
                                {displayLog.redaction.blocked ? <ShieldAlert className="size-3.5 text-destructive" /> : <ShieldCheck className="size-3.5" />}
                                {t('redactionSummary', {
                                    masked: displayLog.redaction.masked_count ?? 0,
                                    restored: displayLog.redaction.restored_count ?? 0,
                                    warned: displayLog.redaction.warned_count ?? 0,
                                })}
                            </span>
                            {(displayLog.redaction.hits ?? []).map((hit, idx) => (
                                <Badge key={idx} variant="outline" className="font-mono text-[11px] bg-background/80">
                                    {hit.kind} ({hit.action}) · {hit.len} × {hit.count}
                                </Badge>
                            ))}
                        </div>
                    ) : null}
                    {showDiagnosticPanel ? (
                        <div
                            className={cn(
                                'flex-initial min-h-0 flex flex-col rounded-2xl border overflow-hidden max-h-[40%]',
                                hasError
                                    ? 'bg-destructive/5 border-destructive/20'
                                    : 'bg-secondary/30 border-border/50',
                            )}
                        >
                            <div
                                className={cn(
                                    'flex items-center gap-2 px-3 py-2.5 shrink-0 cursor-pointer select-none hover:bg-muted/50 transition-colors',
                                    hasError && 'hover:bg-destructive/10',
                                )}
                                onClick={() => setIsDiagnosticExpanded(!isDiagnosticExpanded)}
                            >
                                <DiagnosticIcon className={cn('size-4', hasError ? 'text-destructive' : 'text-muted-foreground')} />
                                <span className={cn('text-sm font-medium', hasError ? 'text-destructive' : 'text-secondary-foreground')}>
                                    {diagnosticTitle}
                                </span>
                                <div className="ml-auto flex items-center gap-2">
                                    {hasAttempts ? (
                                        <Badge
                                            variant="outline"
                                            className={cn(
                                                'text-xs border-0',
                                                hasError
                                                    ? 'bg-destructive/10 text-destructive'
                                                    : 'bg-secondary text-secondary-foreground',
                                            )}
                                        >
                                            {log.total_attempts || log.attempts!.length} {t('attempts')}
                                        </Badge>
                                    ) : null}
                                    {isDiagnosticExpanded ? (
                                        <ChevronUp className="size-4 text-muted-foreground" />
                                    ) : (
                                        <ChevronDown className="size-4 text-muted-foreground" />
                                    )}
                                </div>
                            </div>

                            <AnimatePresence initial={false}>
                                {isDiagnosticExpanded ? (
                                    <motion.div
                                        initial={{ height: 0, opacity: 0 }}
                                        animate={{ height: 'auto', opacity: 1 }}
                                        exit={{ height: 0, opacity: 0 }}
                                        transition={{ duration: 0.2, ease: 'easeInOut' }}
                                        className="overflow-hidden flex flex-col min-h-0"
                                    >
                                        <div className="flex-1 overflow-auto p-2.5 md:p-3 flex flex-col gap-4">
                                            {hasError ? (
                                                <div className="relative pl-1">
                                                    <div className="absolute right-0 top-0">
                                                        <CopyIconButton
                                                            text={log.error ?? ''}
                                                            className="p-1 rounded-md text-destructive/60 hover:text-destructive hover:bg-destructive/10 transition-colors"
                                                            copyIconClassName="size-4"
                                                            checkIconClassName="size-4"
                                                        />
                                                    </div>
                                                    <p className="text-sm text-destructive whitespace-pre-wrap wrap-break-word pr-8 leading-relaxed">
                                                        {sanitizeErrorMessage(log.error)}
                                                    </p>
                                                    {!hasAttempts && legacyErrorTarget ? (
                                                        <div className="mt-3 flex justify-end">
                                                            <AttemptDisableButton
                                                                target={legacyErrorTarget}
                                                                pending={isDisablePending(legacyErrorTarget)}
                                                                onDisable={onOpenDisableDialog}
                                                            />
                                                        </div>
                                                    ) : null}
                                                </div>
                                            ) : null}

                                            {hasAttempts ? (
                                                <div className="flex flex-col gap-2">
                                                    {(() => {
                                                        const attemptsArr = detailLog?.attempts?.length ? detailLog.attempts : log.attempts!;
                                                        const merged: Array<MergedAttempt & { originalIndex: number }> = [];
                                                        for (let i = 0; i < attemptsArr.length; i++) {
                                                            const a = attemptsArr[i];
                                                            const last = merged[merged.length - 1];
                                                            if (
                                                                last && !last.http && !a.http
                                                                && last.channel_id === a.channel_id
                                                                && last.channel_key_id === a.channel_key_id
                                                                && last.model_name === a.model_name
                                                                && last.protocol === a.protocol
                                                                && last.status === a.status
                                                                && (last.msg ?? '') === (a.msg ?? '')
                                                            ) {
                                                                last.repeat += 1;
                                                                last.lastAttemptNum = a.attempt_num;
                                                                last.totalDuration += a.duration;
                                                                continue;
                                                            }
                                                            merged.push({
                                                                ...a,
                                                                repeat: 1,
                                                                lastAttemptNum: a.attempt_num,
                                                                totalDuration: a.duration,
                                                                originalIndex: i,
                                                            });
                                                        }
                                                        return merged.map((attempt, idx) => {
                                                            const statusMeta = getAttemptStatusMeta(attempt.status, t);
                                                            const attemptTarget = attemptTargets[attempt.originalIndex] ?? null;
                                                            const canDisableAttempt = attempt.status === 'failed' && !!attemptTarget?.can_disable_model;
                                                            const sanitizedMsg = attempt.status === 'canceled' ? t('clientCanceled') : sanitizeErrorMessage(attempt.msg);

                                                            return (
                                                                <div
                                                                    key={`${attempt.attempt_num || idx}-${attempt.channel_id}-${attempt.model_name}-${idx}`}
                                                                    className={cn(
                                                                        'text-xs p-2.5 rounded-xl border transition-colors flex flex-col gap-2',
                                                                        statusMeta.containerClassName,
                                                                    )}
                                                                >
                                                                    <div className="flex items-start gap-2">
                                                                        <Badge
                                                                            className={cn(
                                                                                'h-5 shrink-0 px-1.5 text-[10px] font-bold uppercase shadow-none border-0',
                                                                                statusMeta.badgeClassName,
                                                                            )}
                                                                        >
                                                                            {statusMeta.label}
                                                                        </Badge>
                                                                        <div className="min-w-0 flex-1">
                                                                            <div className="flex items-center gap-2">
                                                                                <span className="font-semibold text-foreground">
                                                                                    {formatLogChannelLabel(attempt.channel_name, attempt.protocol)}
                                                                                </span>
                                                                                <span className="text-muted-foreground truncate">
                                                                                    ({attempt.model_name})
                                                                                </span>
                                                                                {attempt.sticky ? (
                                                                                    <Pin className="size-3.5 shrink-0 text-amber-500" />
                                                                                ) : null}
                                                                                {attempt.repeat > 1 ? (
                                                                                    <Badge variant="outline" className="h-5 px-1.5 text-[10px] font-semibold tabular-nums">
                                                                                        ×{attempt.repeat}
                                                                                    </Badge>
                                                                                ) : null}
                                                                            </div>
                                                                        </div>
                                                                        <div className="ml-auto flex items-center gap-2 shrink-0">
                                                                            <span className="text-muted-foreground tabular-nums font-mono">
                                                                                {formatDuration(attempt.totalDuration)}
                                                                            </span>
                                                                            {canDisableAttempt ? (
                                                                                <AttemptDisableButton
                                                                                    target={attemptTarget}
                                                                                    pending={isDisablePending(attemptTarget)}
                                                                                    onDisable={onOpenDisableDialog}
                                                                                />
                                                                            ) : null}
                                                                        </div>
                                                                    </div>
                                                                    {attempt.http ? <UpstreamHTTPDetails info={attempt.http} /> : null}
                                                                    {sanitizedMsg ? (
                                                                        <div className={cn('pl-2 border-l-2 text-[11px] leading-relaxed whitespace-pre-wrap wrap-break-word', statusMeta.messageClassName)}>
                                                                            {sanitizedMsg}
                                                                        </div>
                                                                    ) : null}
                                                                </div>
                                                            );
                                                        });
                                                    })()}
                                                </div>
                                            ) : null}
                                        </div>
                                    </motion.div>
                                ) : null}
                            </AnimatePresence>
                        </div>
                    ) : null}

                    <div className="flex-1 min-h-0 overflow-hidden">
                        <div className="grid grid-cols-1 md:grid-cols-2 gap-4 h-full min-h-0">
                            <div className="flex flex-col rounded-2xl border border-border bg-muted/30 overflow-hidden min-h-0">
                                <div className="flex items-center gap-2 px-3 md:px-4 py-2.5 md:py-3 border-b border-border bg-muted/50 shrink-0">
                                    <Send className="size-4 text-green-500" />
                                    <span className="text-sm font-medium text-card-foreground">{t('requestContent')}</span>
                                    <Badge variant="secondary" className="ml-auto text-xs">
                                        {formatCompactTokenCount(getHeadlineInputTokens(displayLog))} {t('tokens')}
                                    </Badge>
                                </div>
                                <div className="flex-1 overflow-auto min-h-0">
                                    {showContent ? (
                                        <div className="animate-in fade-in duration-150">
                                            <LogContent
                                                kind="request"
                                                content={displayLog.request_content}
                                                requestPreview={displayLog.request_preview}
                                                requestPreviewGapBytes={displayLog.request_preview_gap}
                                                fallbackText={t('noRequestContent')}
                                                isLoading={detailLoading}
                                                parseDelay={0}
                                            />
                                        </div>
                                    ) : null}
                                </div>
                            </div>
                            <div className="flex flex-col rounded-2xl border border-border bg-muted/30 overflow-hidden min-h-0">
                                <div className="flex items-center gap-2 px-3 md:px-4 py-2.5 md:py-3 border-b border-border bg-muted/50 shrink-0">
                                    <MessageSquare className="size-4 text-purple-500" />
                                    <span className="text-sm font-medium text-card-foreground">{t('responseContent')}</span>
                                    <Badge variant="secondary" className="ml-auto text-xs">
                                        {formatCompactTokenCount(displayLog.output_tokens)} {t('tokens')}
                                    </Badge>
                                    <OutputSpeedBadge speed={outputSpeed} />
                                </div>
                                <div className="flex-1 overflow-auto min-h-0">
                                    {showContent ? (
                                        <div className="animate-in fade-in duration-150">
                                            <LogContent
                                                kind="response"
                                                content={displayLog.response_content}
                                                fallbackText={t('noResponseContent')}
                                                isLoading={detailLoading}
                                                parseDelay={0}
                                            />
                                        </div>
                                    ) : null}
                                </div>
                            </div>
                        </div>
                    </div>
                </div>
            </MorphingDialogDescription>

            <div className="flex flex-wrap items-center gap-3 md:gap-4 pt-4 mt-auto text-xs text-muted-foreground shrink-0">
                <div className="flex items-center gap-1.5">
                    <Clock className="size-3.5" style={{ color: brandColor }} />
                    <span className="tabular-nums">{formatTime(log.time)}</span>
                </div>
                <RequestClientBadge apiKeyName={requestAPIKeyName} clientIcon={displayLog.request_client_icon} />
                {displayLog.video ? <VideoTiming log={displayLog} liveMs={liveElapsedMs} /> : (
                    <div className="flex items-center gap-1.5">
                        <Zap className={cn('size-3.5 text-amber-500', displayLog.processing && 'animate-pulse')} />
                        <span>
                            {t('duration')}: {durationPairText(displayLog.ftut, liveElapsedMs, displayLog.use_time)}
                        </span>
                    </div>
                )}
            </div>
        </MorphingDialogContent>
    );
}

export const LogCard = memo(function LogCard({ log, siteTargets }: { log: RelayLog; siteTargets: LogSiteActionTargets | null }) {
    const t = useTranslations('log.card');
    const displayActualModelName = useMemo(
        () => log.actual_model_name?.trim() || log.request_model_name?.trim() || '',
        [log.actual_model_name, log.request_model_name],
    );
    const { Avatar: ModelAvatar, color: brandColor } = useMemo(
        () => getModelIcon(displayActualModelName),
        [displayActualModelName]
    );
    const requestAPIKeyName = useMemo(() => log.request_api_key_name?.trim() ?? '', [log.request_api_key_name]);
    const disableMutation = useUpdateSiteChannelModelDisabled();

    const isClientCanceled = !log.processing && log.status_code === 499;
    const hasError = !log.processing && !!log.error && !isClientCanceled;
    const cancellationMessage = `499 · ${t('clientCanceled')}`;
    const hasAttempts = (log.attempts?.length ?? 0) > 0;
    const hasMultipleAttempts = (log.attempts?.length ?? 0) > 1;
    const cacheHitRate = getCacheHitRate(log);
    const [confirmDisableOpen, setConfirmDisableOpen] = useState(false);
    const [activeDisableTarget, setActiveDisableTarget] = useState<LogSiteActionTarget | null>(null);
    const [pendingDisableKey, setPendingDisableKey] = useState<string | null>(null);

    const attemptTargets = siteTargets?.attempt_targets ?? [];
    const legacyErrorTarget = siteTargets?.legacy_error_target ?? null;
    const showDiagnosticPanel = hasError || isClientCanceled || hasAttempts;
    const attemptTitle = log.network ? t('attemptDetails') : t('attemptResults');
    const diagnosticTitle = isClientCanceled ? cancellationMessage : hasAttempts ? attemptTitle : t('errorInfo');
    const diagnosticIcon = isClientCanceled ? CircleOff : hasAttempts ? RotateCw : AlertCircle;
    const DiagnosticIcon = diagnosticIcon;
    const liveElapsedMs = useLiveProcessingMs(log);
    const outputSpeed = log.processing
        || log.success === false
        || log.status_code === 499
        || !!log.error
        ? null
        : formatOutputSpeed(log.output_tokens, log.ftut, log.use_time);

    const openDisableDialog = useCallback((target: LogSiteActionTarget) => {
        if (!target.can_disable_model || target.model_disabled) return;
        setActiveDisableTarget(target);
        setConfirmDisableOpen(true);
    }, []);

    const handleConfirmDisableOpenChange = (open: boolean) => {
        if (!open && disableMutation.isPending) return;
        setConfirmDisableOpen(open);
        if (!open) {
            setActiveDisableTarget(null);
        }
    };

    const confirmDisableModel = () => {
        if (!activeDisableTarget || !activeDisableTarget.can_disable_model || activeDisableTarget.model_disabled) return;

        const target = activeDisableTarget;
        const targetKey = makeDisableTargetKey(target);
        setPendingDisableKey(targetKey);

        disableMutation.mutate(
            {
                siteId: target.site_id,
                accountId: target.account_id,
                payload: [
                    {
                        group_key: target.group_key,
                        model_name: target.model_name,
                        disabled: true,
                    },
                ],
            },
            {
                onSuccess: () => {
                    setConfirmDisableOpen(false);
                    setActiveDisableTarget(null);
                    toast.success(`已禁用 ${target.group_name} / ${target.model_name}`);
                },
                onError: (error) => {
                    toast.error(error.message);
                },
                onSettled: () => {
                    setPendingDisableKey(null);
                },
            },
        );
    };

    const isDisablePending = useCallback((target: LogSiteActionTarget | null) => {
        if (!target || !pendingDisableKey) return false;
        return pendingDisableKey === makeDisableTargetKey(target);
    }, [pendingDisableKey]);

    return (
        <TooltipProvider>
            <MorphingDialog>
                <MorphingDialogTrigger
                    className={cn(
                        'rounded-3xl border bg-card w-full text-left',
                        hasError ? 'border-destructive/40' : 'border-border',
                    )}
                >
                    <div className={cn('p-4 grid grid-cols-[auto_1fr] gap-4', hasError ? 'items-start' : 'items-center')}>
                        <ModelAvatar size={40} />
                        <div className="min-w-0 flex flex-col gap-3">
                            <div className="flex items-start gap-3 min-w-0">
                                <div className="flex min-w-0 flex-1 items-center gap-2 text-sm">
                                    <span className="font-semibold text-card-foreground truncate" title={log.request_model_name}>
                                        {log.request_model_name}
                                    </span>
                                    <ArrowRight className="size-3.5 shrink-0 text-muted-foreground/50" />
                                    {log.processing ? (
                                        <ProcessingBadge log={log} />
                                    ) : hasMultipleAttempts ? (
                                        <RetryBadgeWithTooltip
                                            channelName={formatLogChannelLabel(log.channel_name, log.protocol)}
                                            brandColor={brandColor}
                                            attempts={log.attempts!}
                                        />
                                    ) : (
                                        <Badge
                                            variant="secondary"
                                            className="shrink-0 text-xs px-1.5 py-0"
                                            style={{ backgroundColor: `${brandColor}15`, color: brandColor }}
                                        >
                                            {formatLogChannelLabel(log.channel_name, log.protocol)}
                                        </Badge>
                                    )}
                                    <span className="text-muted-foreground truncate" title={displayActualModelName}>
                                        {displayActualModelName}
                                    </span>
                                    {log.attempts?.some((attempt) => attempt.sticky) ? (
                                        <Pin className="size-3.5 shrink-0 text-amber-500" />
                                    ) : null}
                                </div>
                                <div className="flex items-center gap-1.5 shrink-0">
                                    <RedactionBadge log={log} />
                                    <WSModeBadge log={log} />
                                </div>
                            </div>
                            <div className="grid grid-cols-2 md:grid-cols-3 lg:grid-cols-[minmax(0,0.9fr)_minmax(0,0.85fr)_minmax(0,1.05fr)_minmax(0,1.55fr)_minmax(0,1.2fr)_minmax(0,1fr)] gap-x-4 gap-y-2 text-xs tabular-nums text-muted-foreground">
                                <div className="flex items-center gap-1.5">
                                    <Clock className="size-3.5 shrink-0" style={{ color: brandColor }} />
                                    <span>{formatTime(log.time)}</span>
                                </div>
                                <div className="@container flex items-center gap-1">
                                    <RequestClientBadge apiKeyName={requestAPIKeyName} clientIcon={log.request_client_icon} />
                                    {log.network && <NetworkSignalBadge score={log.network.score} attempts={log.attempts} />}
                                </div>
                                {log.video ? <VideoTiming log={log} liveMs={liveElapsedMs} /> : (
                                    <>
                                        <div className="flex items-center gap-1.5">
                                            <Zap className={cn('size-3.5 shrink-0 text-amber-500', log.processing && 'animate-pulse')} />
                                            <span
                                                className="whitespace-nowrap"
                                                title={`${t('duration')}: ${t('firstToken')} / ${t('totalTime')}`}
                                            >
                                                {durationPairText(log.ftut, liveElapsedMs, log.use_time)}
                                            </span>
                                        </div>
                                        <div className="flex min-w-0 items-center gap-1.5">
                                            <ArrowDownToLine className={cn('size-3.5 shrink-0', hasCacheTokens(log) ? 'text-sky-500' : 'text-green-500')} />
                                            <span className="flex min-w-0 items-center gap-1 whitespace-nowrap">
                                                {t('input')}
                                                <span className="tabular-nums">{formatCompactTokenCount(getHeadlineInputTokens(log))}</span>
                                                {hasCacheTokens(log) && log.cache_read_tokens != null && log.cache_read_tokens > 0 ? (
                                                    <>
                                                        <Badge
                                                            variant="secondary"
                                                            className="shrink-0 px-1.5 py-0 text-[11px] bg-sky-500/15 text-sky-600 dark:text-sky-400"
                                                            title={t('cacheRead')}
                                                        >
                                                            {formatCompactTokenCount(log.cache_read_tokens)}
                                                        </Badge>
                                                        <Tooltip>
                                                            <TooltipTrigger asChild>
                                                                <Badge
                                                                    variant="secondary"
                                                                    className="shrink-0 cursor-help px-1.5 py-0 text-[11px] bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
                                                                    aria-label={`${t('cacheHitRate')} ${cacheHitRate.toFixed(1)}%`}
                                                                >
                                                                    {cacheHitRate.toFixed(1)}%
                                                                </Badge>
                                                            </TooltipTrigger>
                                                            <TooltipContent>{t('cacheHitRate')}</TooltipContent>
                                                        </Tooltip>
                                                    </>
                                                ) : null}
                                            </span>
                                        </div>
                                        <div className="flex items-center gap-1.5">
                                            <ArrowUpFromLine className="size-3.5 shrink-0 text-purple-500" />
                                            <span className="flex min-w-0 items-center whitespace-nowrap">
                                                {t('output')} {formatCompactTokenCount(log.output_tokens)}
                                                <OutputSpeedBadge speed={outputSpeed} />
                                            </span>
                                        </div>
                                    </>
                                )}
                            </div>
                            {isClientCanceled ? (
                                <div className="flex items-center gap-1.5 text-xs text-muted-foreground">
                                    <CircleOff className="size-3.5 shrink-0" />
                                    <span>{cancellationMessage}</span>
                                </div>
                            ) : hasError ? (
                                <div className="p-2.5 rounded-xl bg-destructive/10 border border-destructive/20 overflow-hidden">
                                    <p className="text-xs text-destructive line-clamp-2">{sanitizeErrorMessage(log.error)}</p>
                                </div>
                            ) : null}
                        </div>
                    </div>
                </MorphingDialogTrigger>

                <MorphingDialogContainer>
                    <LogDetailDialog
                        log={log}
                        ModelAvatar={ModelAvatar}
                        brandColor={brandColor}
                        displayActualModelName={displayActualModelName}
                        requestAPIKeyName={requestAPIKeyName}
                        liveElapsedMs={liveElapsedMs}
                        outputSpeed={outputSpeed}
                        hasError={hasError}
                        hasAttempts={hasAttempts}
                        hasMultipleAttempts={hasMultipleAttempts}
                        showDiagnosticPanel={showDiagnosticPanel}
                        diagnosticTitle={diagnosticTitle}
                        DiagnosticIcon={DiagnosticIcon}
                        attemptTargets={attemptTargets}
                        legacyErrorTarget={legacyErrorTarget}
                        isDisablePending={isDisablePending}
                        onOpenDisableDialog={openDisableDialog}
                    />
                </MorphingDialogContainer>
            </MorphingDialog>
            {activeDisableTarget?.can_disable_model ? (
                <AlertDialog open={confirmDisableOpen} onOpenChange={handleConfirmDisableOpenChange}>
                    <AlertDialogContent>
                        <AlertDialogHeader>
                            <AlertDialogTitle>确认禁用站点模型</AlertDialogTitle>
                            <AlertDialogDescription>
                                将在 {activeDisableTarget.site_name} / {activeDisableTarget.account_name} / {activeDisableTarget.group_name} 中禁用模型 {activeDisableTarget.model_name}。
                                禁用后对应投影渠道和分组会刷新为最新状态。
                            </AlertDialogDescription>
                        </AlertDialogHeader>
                        <AlertDialogFooter>
                            <AlertDialogCancel disabled={disableMutation.isPending}>取消</AlertDialogCancel>
                            <AlertDialogAction
                                onClick={confirmDisableModel}
                                disabled={disableMutation.isPending}
                                className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
                            >
                                {disableMutation.isPending ? '禁用中...' : '确认禁用'}
                            </AlertDialogAction>
                        </AlertDialogFooter>
                    </AlertDialogContent>
                </AlertDialog>
            ) : null}
        </TooltipProvider>
    );
});
