'use client';

import { formatCacheHitRate, useClearStats, useStatsDaily, useStatsHourly, useStatsTotal } from '@/api/endpoints/stats';
import { ChartContainer, ChartTooltip, ChartTooltipContent } from '@/components/ui/chart';
import { useMemo, useState } from 'react';
import { Area, AreaChart, CartesianGrid, XAxis, YAxis } from 'recharts';
import { useTranslations } from 'next-intl';
import { formatCount, formatTokens, formatTime } from '@/lib/utils';
import dayjs from 'dayjs';
import { AnimatedNumber } from '@/components/common/AnimatedNumber';
import { Tabs, TabsList, TabsTrigger } from '@/components/animate-ui/components/animate/tabs';
import { useHomeViewStore, type ChartPeriod } from '@/components/modules/home/store';
import { Button } from '@/components/ui/button';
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
import { Trash2 } from 'lucide-react';
import { toast } from 'sonner';
import { recentStats } from '@/lib/stats-period';
import { ListStatus } from '@/components/common/ListStatus';

type Formatted = { value: string; unit: string };

type MetricsRow = {
    requests: Formatted;
    inputTokens: Formatted;
    outputTokens: Formatted;
    cacheReadTokens: Formatted;
    cacheHitRate: Formatted;
    totalTokens: Formatted;
    waitTime: Formatted;
};

type HeroValue = {
    value: string | undefined;
    unit: string;
};

type ChartPoint = { date: string; total_token: number };

const PERIOD_KEY: Record<ChartPeriod, 'today' | 'last7Days' | 'last30Days' | 'allTime'> = {
    '1': 'today',
    '7': 'last7Days',
    '30': 'last30Days',
    all: 'allTime',
};

function buildMetrics(
    requests: number,
    inputTokens: number,
    outputTokens: number,
    cacheReadTokens: number,
    waitTime: number
): MetricsRow {
    return {
        requests: formatCount(requests).formatted,
        inputTokens: formatTokens(inputTokens).formatted,
        outputTokens: formatTokens(outputTokens).formatted,
        cacheReadTokens: formatTokens(cacheReadTokens).formatted,
        cacheHitRate: formatCacheHitRate(inputTokens, cacheReadTokens).formatted,
        totalTokens: formatTokens(inputTokens + outputTokens).formatted,
        waitTime: formatTime(waitTime).formatted,
    };
}

export function StatsChart() {
    const t = useTranslations('home.summary');

    const { data: statsTotal } = useStatsTotal();
    const daily = useStatsDaily();
    const hourly = useStatsHourly();
    const statsDaily = daily.data;
    const statsHourly = hourly.data;
    const clearStats = useClearStats();
    const [clearStatsOpen, setClearStatsOpen] = useState(false);
    const [clearStatsFinalOpen, setClearStatsFinalOpen] = useState(false);

    const period = useHomeViewStore((state) => state.chartPeriod);
    const setChartPeriod = useHomeViewStore((state) => state.setChartPeriod);

    const sortedDaily = useMemo(() => {
        if (!statsDaily) return [];
        return [...statsDaily].sort((a, b) => a.date.localeCompare(b.date));
    }, [statsDaily]);

    const { hero, metrics, chartData } = useMemo<{
        hero: HeroValue;
        metrics: MetricsRow;
        chartData: ChartPoint[];
    }>(() => {
        const emptyMetrics = buildMetrics(0, 0, 0, 0, 0);
        const emptyHero: HeroValue = { value: undefined, unit: '' };

        if (period === 'all') {
            // 累计档：优先使用 statsTotal；否则 fallback 到 statsDaily 全量聚合
            const points: ChartPoint[] = sortedDaily.map((stat) => ({
                date: dayjs(stat.date).format('MM/DD'),
                total_token: stat.total_token.raw,
            }));

            if (statsTotal) {
                return {
                    hero: {
                        value: statsTotal.total_token.formatted.value,
                        unit: statsTotal.total_token.formatted.unit,
                    },
                    metrics: buildMetrics(
                        statsTotal.request_count.raw,
                        statsTotal.input_token.raw,
                        statsTotal.output_token.raw,
                        statsTotal.cache_read_token.raw,
                        statsTotal.wait_time.raw
                    ),
                    chartData: points,
                };
            }

            if (sortedDaily.length === 0) {
                return { hero: emptyHero, metrics: emptyMetrics, chartData: [] };
            }

            const total_token = sortedDaily.reduce((acc, s) => acc + s.total_token.raw, 0);
            const requests = sortedDaily.reduce((acc, s) => acc + s.request_count.raw, 0);
            const inputTokens = sortedDaily.reduce((acc, s) => acc + s.input_token.raw, 0);
            const outputTokens = sortedDaily.reduce((acc, s) => acc + s.output_token.raw, 0);
            const cacheReadTokens = sortedDaily.reduce((acc, s) => acc + s.cache_read_token.raw, 0);
            const wait = sortedDaily.reduce((acc, s) => acc + s.wait_time.raw, 0);
            const tokenFmt = formatTokens(total_token).formatted;
            return {
                hero: { value: tokenFmt.value, unit: tokenFmt.unit },
                metrics: buildMetrics(requests, inputTokens, outputTokens, cacheReadTokens, wait),
                chartData: points,
            };
        }

        if (period === '1') {
            // 今日档：聚合 statsHourly
            if (!statsHourly) {
                return { hero: emptyHero, metrics: emptyMetrics, chartData: [] };
            }
            const points: ChartPoint[] = statsHourly.map((stat) => ({
                date: `${stat.hour}:00`,
                total_token: stat.total_token.raw,
            }));
            const total_token = statsHourly.reduce((acc, s) => acc + s.total_token.raw, 0);
            const requests = statsHourly.reduce((acc, s) => acc + s.request_count.raw, 0);
            const inputTokens = statsHourly.reduce((acc, s) => acc + s.input_token.raw, 0);
            const outputTokens = statsHourly.reduce((acc, s) => acc + s.output_token.raw, 0);
            const cacheReadTokens = statsHourly.reduce((acc, s) => acc + s.cache_read_token.raw, 0);
            const wait = statsHourly.reduce((acc, s) => acc + s.wait_time.raw, 0);
            const tokenFmt = formatTokens(total_token).formatted;
            return {
                hero: { value: tokenFmt.value, unit: tokenFmt.unit },
                metrics: buildMetrics(requests, inputTokens, outputTokens, cacheReadTokens, wait),
                chartData: points,
            };
        }

        // 7 / 30 天：聚合 statsDaily
        const days = Number(period);
        const recent = recentStats(sortedDaily, statsHourly?.[0]?.date, days);
        const points: ChartPoint[] = recent.map((stat) => ({
            date: dayjs(stat.date).format('MM/DD'),
            total_token: stat.total_token.raw,
        }));

        if (recent.length === 0) {
            return { hero: emptyHero, metrics: emptyMetrics, chartData: [] };
        }

        const total_token = recent.reduce((acc, s) => acc + s.total_token.raw, 0);
        const requests = recent.reduce((acc, s) => acc + s.request_count.raw, 0);
        const inputTokens = recent.reduce((acc, s) => acc + s.input_token.raw, 0);
        const outputTokens = recent.reduce((acc, s) => acc + s.output_token.raw, 0);
        const cacheReadTokens = recent.reduce((acc, s) => acc + s.cache_read_token.raw, 0);
        const wait = recent.reduce((acc, s) => acc + s.wait_time.raw, 0);
        const tokenFmt = formatTokens(total_token).formatted;
        return {
            hero: { value: tokenFmt.value, unit: tokenFmt.unit },
            metrics: buildMetrics(requests, inputTokens, outputTokens, cacheReadTokens, wait),
            chartData: points,
        };
    }, [period, statsTotal, statsHourly, sortedDaily]);

    const chartConfig = useMemo(
        () => ({
            total_token: { label: t('headline.allTime') },
        }),
        [t]
    );

    const heroUnitSuffix = hero.unit;

    return (
        <section className="rounded-3xl bg-card border-card-border border text-card-foreground custom-shadow">
            {/* Header: hero + tabs */}
            <header className="px-5 pt-5 pb-4 flex flex-col gap-4 md:flex-row md:items-start md:justify-between">
                <div>
                    <p className="text-xs text-muted-foreground">{t(`headline.${PERIOD_KEY[period]}`)}</p>
                    <p className="mt-1 text-4xl md:text-5xl font-semibold tabular-nums tracking-tight">
                        {hero.value === undefined ? (
                            <span className="text-muted-foreground">—</span>
                        ) : (
                            <>
                                <AnimatedNumber key={hero.unit} value={hero.value} />
                                {heroUnitSuffix && (
                                    <span className="ml-1 text-xl text-muted-foreground">{heroUnitSuffix}</span>
                                )}
                            </>
                        )}
                    </p>
                </div>
                <div className="flex flex-col items-stretch gap-2 sm:flex-row sm:items-center">
                    <Tabs value={period} onValueChange={(v) => setChartPeriod(v as ChartPeriod)}>
                        <TabsList>
                            <TabsTrigger value="1">{t('periods.today')}</TabsTrigger>
                            <TabsTrigger value="7">{t('periods.last7Days')}</TabsTrigger>
                            <TabsTrigger value="30">{t('periods.last30Days')}</TabsTrigger>
                            <TabsTrigger value="all">{t('periods.allTime')}</TabsTrigger>
                        </TabsList>
                    </Tabs>
                    <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={() => setClearStatsOpen(true)}
                        disabled={clearStats.isPending}
                        title={t('clearStats')}
                    >
                        <Trash2 />
                        {t('clearStats')}
                    </Button>
                </div>
            </header>

            {(period === '7' || period === '30') && (
                <ListStatus query={{ isLoading: daily.isLoading || hourly.isLoading, isError: daily.isError || hourly.isError }}
                    count={chartData.length} retry={() => Promise.all([daily.refetch(), hourly.refetch()])} />
            )}
            {/* Metrics row */}
            <div className="mx-5 flex flex-wrap items-baseline gap-x-5 gap-y-2 border-t border-border/60 py-3 text-sm tabular-nums">
                <StatItem label={t('metrics.requests')} value={metrics.requests} />
                <StatItem label={t('metrics.inputTokens')} value={metrics.inputTokens} />
                <StatItem label={t('metrics.outputTokens')} value={metrics.outputTokens} />
                <StatItem label={t('metrics.cacheHits')} value={metrics.cacheReadTokens} />
                <StatItem label={t('metrics.cacheHitRate')} value={metrics.cacheHitRate} />
                <StatItem label={t('metrics.totalTokens')} value={metrics.totalTokens} />
                <StatItem label={t('metrics.waitTime')} value={metrics.waitTime} />
            </div>

            {/* Area chart — only total_token */}
            <ChartContainer config={chartConfig} className="h-40 w-full">
                <AreaChart accessibilityLayer data={chartData}>
                    <defs>
                        <linearGradient id="total_token" x1="0" y1="0" x2="0" y2="1">
                            <stop offset="5%" stopColor="var(--chart-1)" stopOpacity={0.35} />
                            <stop offset="95%" stopColor="var(--chart-1)" stopOpacity={0.05} />
                        </linearGradient>
                    </defs>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} />
                    <XAxis dataKey="date" tickLine={false} axisLine={false} />
                    <YAxis
                        tickLine={false}
                        axisLine={false}
                        tickFormatter={(value) => {
                            const formatted = formatTokens(value);
                            return `${formatted.formatted.value}${formatted.formatted.unit}`;
                        }}
                    />
                    <ChartTooltip cursor={false} content={<ChartTooltipContent indicator="line" formatter={(value) => {
                        const token = formatTokens(Number(value)).formatted;
                        return `${t('metrics.totalTokens')}: ${token.value}${token.unit}`;
                    }} />} />
                    <Area
                        type="monotone"
                        dataKey="total_token"
                        stroke="var(--chart-1)"
                        fill="url(#total_token)"
                    />
                </AreaChart>
            </ChartContainer>
            <AlertDialog open={clearStatsOpen} onOpenChange={setClearStatsOpen}>
                <AlertDialogContent>
                    <AlertDialogHeader>
                        <AlertDialogTitle>{t('clearStatsTitle')}</AlertDialogTitle>
                        <AlertDialogDescription>{t('clearStatsDescription')}</AlertDialogDescription>
                    </AlertDialogHeader>
                    <AlertDialogFooter>
                        <AlertDialogCancel>{t('cancel')}</AlertDialogCancel>
                        <AlertDialogAction onClick={() => {
                            setClearStatsOpen(false);
                            setClearStatsFinalOpen(true);
                        }}>
                            {t('clearStatsContinue')}
                        </AlertDialogAction>
                    </AlertDialogFooter>
                </AlertDialogContent>
            </AlertDialog>
            <AlertDialog open={clearStatsFinalOpen} onOpenChange={(open) => {
                if (!clearStats.isPending) setClearStatsFinalOpen(open);
            }}>
                <AlertDialogContent>
                    <AlertDialogHeader>
                        <AlertDialogTitle>{t('clearStatsFinalTitle')}</AlertDialogTitle>
                        <AlertDialogDescription>{t('clearStatsFinalDescription')}</AlertDialogDescription>
                    </AlertDialogHeader>
                    <AlertDialogFooter>
                        <AlertDialogCancel disabled={clearStats.isPending}>{t('cancel')}</AlertDialogCancel>
                        <AlertDialogAction
                            onClick={() => clearStats.mutate(undefined, {
                                onSuccess: () => {
                                    setClearStatsFinalOpen(false);
                                    toast.success(t('clearStatsSuccess'));
                                },
                                onError: (error) => toast.error(t('clearStatsFailed'), { description: error.message }),
                            })}
                            disabled={clearStats.isPending}
                            className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
                        >
                            {t('clearStatsConfirm')}
                        </AlertDialogAction>
                    </AlertDialogFooter>
                </AlertDialogContent>
            </AlertDialog>
        </section>
    );
}

function StatItem({ label, value }: { label: string; value: Formatted | undefined }) {
    return (
        <div className="flex items-baseline gap-1.5">
            <span className="text-xs text-muted-foreground">{label}</span>
            <span className="font-medium">
                {value ? (
                    <>
                        <AnimatedNumber key={value.unit} value={value.value} />
                        {value.unit && (
                            <span className="ml-0.5 text-xs text-muted-foreground">{value.unit}</span>
                        )}
                    </>
                ) : (
                    <span className="text-muted-foreground">—</span>
                )}
            </span>
        </div>
    );
}
