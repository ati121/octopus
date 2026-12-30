// 与后端 time.Duration 可容纳的最大分钟数一致。
export const maxStatsSaveMinutes = 153722867;

export function validStatsInterval(value: string) {
    return /^\d+$/.test(value) && Number(value) >= 1 && Number(value) <= maxStatsSaveMinutes;
}

export function recentStats<T extends { date: string }>(rows: T[], today: string | undefined, days: number) {
    // 小时统计提供服务端当天的 YYYYMMDD。UTC 只用于日历运算，不转换统计时区。
    if (!today || !/^\d{8}$/.test(today)) return [];
    const start = new Date(Date.UTC(+today.slice(0, 4), +today.slice(4, 6) - 1, +today.slice(6) - days + 1));
    const first = start.toISOString().slice(0, 10).replaceAll('-', '');
    return rows.filter(({ date }) => date >= first && date <= today);
}
