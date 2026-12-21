import { useTranslations } from 'next-intl';
import type { UpstreamHTTP } from '@/api/endpoints/log';
import { formatDurationCompact } from '@/lib/log-duration';

function bytes(n: number) {
    if (n < 1024) return `${n} B`;
    if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KiB`;
    return `${(n / 1024 ** 2).toFixed(2)} MiB`;
}

function requestBody(info: UpstreamHTTP) {
    const { request_bytes: size, zstd_original_bytes: original } = info;
    if (size == null) return null;
    return {
        sizes: original != null ? `${bytes(original)} → ${bytes(size)}` : bytes(size),
        saved: original != null && original > size ? ((1 - size / original) * 100).toFixed(1) : null,
    };
}

function RequestLine({ index }: { index: number }) {
    const t = useTranslations('log.card.network');
    const channel = useTranslations('channel.form');
    return (
        <span className="inline-flex items-center gap-1.5">
            {t('line')}
            <span className={index > 0 ? 'font-medium text-orange-700 dark:text-orange-300' : 'font-medium text-foreground'}>
                {index > 0 ? channel('backup', { index }) : channel('primary')}
            </span>
        </span>
    );
}

export function UpstreamHTTPPreview({ info }: { info: UpstreamHTTP }) {
    const t = useTranslations('log.card.http');
    const n = useTranslations('log.card.network');
    const body = requestBody(info);
    // Only compare consecutive phases. DNS/TCP/TLS are already in acquire_ms;
    // the two cumulative timings below start at different points.
    const phases = [
        [t('acquire'), info.acquire_ms],
        [n('write'), info.write_ms],
        [n('wait'), info.wait_ms],
    ] as const;
    const total = phases.reduce((sum, [, ms]) => sum + (ms ?? 0), 0);
    const handshake = [['DNS', info.dns_ms], ['TCP', info.tcp_ms], ['TLS', info.tls_ms]] as const;

    return (
        <div className="space-y-2 text-muted-foreground">
            {info.line_index != null && <RequestLine index={info.line_index} />}
            <div className="flex flex-wrap items-center justify-between gap-x-2 gap-y-1">
                {info.reused != null && <span>{info.reused ? t('reused') : t('fresh')}</span>}
                {info.idle_ms != null && <span>{t('idle')} {formatDurationCompact(info.idle_ms)}</span>}
                {info.tls_resumed && <span>{t('resumed')}</span>}
                {info.write_ms == null && <span className="text-destructive">{n('incomplete')}</span>}
            </div>
            {handshake.some(([, ms]) => ms != null) && (
                <div className="flex flex-wrap justify-between gap-x-2 gap-y-1">
                    {handshake.map(([label, ms]) => ms != null && (
                        <span key={label}>{label} <span className="text-foreground">{formatDurationCompact(ms)}</span></span>
                    ))}
                </div>
            )}
            {phases.some(([, ms]) => ms != null) && (
                <dl className="grid grid-cols-[auto_1fr_auto] items-center gap-x-3 gap-y-1.5 border-t pt-2">
                    {phases.map(([label, ms]) => ms != null && (
                        <div key={label} className="col-span-full grid grid-cols-subgrid items-center">
                            <dt>{label}</dt>
                            <dd className="col-span-2 grid grid-cols-subgrid items-center text-right font-semibold text-foreground">
                                <span aria-hidden="true" className="h-1 overflow-hidden rounded-full bg-foreground/10">
                                    {ms > 0 && <span className="block h-full min-w-px rounded-full bg-sky-500" style={{ width: `${ms / total * 100}%` }} />}
                                </span>
                                {formatDurationCompact(ms)}
                            </dd>
                        </div>
                    ))}
                </dl>
            )}
            {(info.relay_to_write_ms != null || info.first_flush_ms != null) && (
                <dl className="grid grid-cols-[1fr_auto] gap-x-2 gap-y-1 border-t pt-2">
                    {info.relay_to_write_ms != null && (
                        <><dt>{n('relayToWrite')}</dt><dd className="text-right font-medium text-foreground">{formatDurationCompact(info.relay_to_write_ms)}</dd></>
                    )}
                    {info.first_flush_ms != null && (
                        <><dt>{n('firstFlush')}</dt><dd className="text-right font-medium text-foreground">{formatDurationCompact(info.first_flush_ms)}</dd></>
                    )}
                </dl>
            )}
            {body && (
                <dl className="grid grid-cols-[auto_1fr] gap-x-2 gap-y-1 border-t pt-2">
                    <dt>{n('body')}</dt>
                    <dd className="text-right font-medium text-foreground">{body.sizes}</dd>
                    {body.saved && (
                        <><dt>zstd</dt><dd className="text-right font-semibold text-emerald-700 dark:text-emerald-400">{t('saved', { percent: body.saved })}</dd></>
                    )}
                </dl>
            )}
        </div>
    );
}

export function UpstreamHTTPDetails({ info }: { info: UpstreamHTTP }) {
    const t = useTranslations('log.card.http');
    const phases = [
        [t('acquire'), info.acquire_ms],
        [t('write'), info.write_ms],
        [t('wait'), info.wait_ms],
        [t('firstFlush'), info.first_flush_ms],
    ] as const;
    const handshake = [
        ['DNS', info.dns_ms], ['TCP', info.tcp_ms], ['TLS', info.tls_ms],
    ] as const;
    const body = requestBody(info);
    return (
        <div className="space-y-2 rounded-lg border bg-background/70 px-3 py-2 text-xs text-muted-foreground tabular-nums">
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <span className="font-medium text-foreground">{t('connection')} {info.protocol}</span>
                {info.line_index != null && <RequestLine index={info.line_index} />}
                {info.reused != null && <span>{info.reused ? t('reused') : t('fresh')}</span>}
                {info.idle_ms != null && <span>{t('idle')} {formatDurationCompact(info.idle_ms)}</span>}
                {info.tls_resumed && <span>{t('resumed')}</span>}
                {info.relay_to_write_ms != null && (
                    <span className="md:ml-auto">{t('relayToWrite')} <strong className="font-medium text-foreground">{formatDurationCompact(info.relay_to_write_ms)}</strong></span>
                )}
            </div>
            <dl className="grid grid-cols-2 gap-2 md:grid-cols-4">
                {phases.map(([label, ms]) => ms != null && (
                    <div key={label}>
                        <dt>{label}</dt>
                        <dd className="font-medium text-foreground">{formatDurationCompact(ms)}</dd>
                    </div>
                ))}
            </dl>
            {handshake.some(([, ms]) => ms != null) && (
                <div className="flex flex-wrap gap-x-3 gap-y-1">
                    <span>{t('handshake')}</span>
                    {handshake.map(([label, ms]) => ms != null && <span key={label}>{label} {formatDurationCompact(ms)}</span>)}
                </div>
            )}
            {body && (
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <span>{t('body')}</span>
                    <span className="font-medium text-foreground">{body.sizes}</span>
                    {body.saved && (
                        <span className="text-emerald-700 dark:text-emerald-300">zstd · {t('saved', { percent: body.saved })}</span>
                    )}
                </div>
            )}
        </div>
    );
}
