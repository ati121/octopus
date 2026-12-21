import { useTranslations } from 'next-intl';
import type { UpstreamHTTP } from '@/api/endpoints/log';
import { formatDurationCompact } from '@/lib/log-duration';

function bytes(n: number) {
    if (n < 1024) return `${n} B`;
    if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KiB`;
    return `${(n / 1024 ** 2).toFixed(2)} MiB`;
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
    const original = info.zstd_original_bytes;
    const size = info.request_bytes;
    return (
        <div className="space-y-2 rounded-lg border bg-background/70 px-3 py-2 text-xs text-muted-foreground tabular-nums">
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <span className="font-medium text-foreground">{t('connection')} {info.protocol}</span>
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
            {size != null && (
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <span>{t('body')}</span>
                    <span className="font-medium text-foreground">{original != null && `${bytes(original)} → `}{bytes(size)}</span>
                    {original != null && original > size && (
                        <span className="text-emerald-700 dark:text-emerald-300">zstd · {t('saved', { percent: ((1 - size / original) * 100).toFixed(1) })}</span>
                    )}
                </div>
            )}
        </div>
    );
}
