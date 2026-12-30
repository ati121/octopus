type Entry = { time: number; id: number; video?: unknown; processing?: boolean };

export function newestFirst(a: Entry, b: Entry) {
    return b.time - a.time || b.id - a.id;
}

export function mergeLogPages<T extends Entry>(pages: { logs: T[] }[], incoming?: T) {
    const byID = new Map<number, T>();
    for (const page of pages) {
        // 翻页可能再次读到先前额外保留的视频，采用新页的完成状态。
        for (const row of page.logs) byID.set(row.id, row);
    }
    if (incoming) byID.set(incoming.id, { ...byID.get(incoming.id), ...incoming });
    return [...byID.values()].sort(newestFirst);
}

// 每页溢出的记录顺延到下一页。额外保留的处理中视频不参与游标计算。
export function insertLiveLog<T extends Entry>(pages: Array<{
    logs: T[];
    has_more: boolean;
    next_cursor?: { time: number; id: number } | null;
}>, log: T, pageSize: number) {
    const rows = mergeLogPages(pages, log);
    const last = pages.length - 1;
    return pages.map((page, index) => {
        const end = (index + 1) * pageSize;
        const logs = rows.slice(end - pageSize, end);
        const boundary = logs.at(-1);
        const more = rows.length > end || pages[last].has_more;
        if (index === last) {
            logs.push(...rows.slice(end).filter((item) => item.video && item.processing));
        }
        return {
            ...page, logs, has_more: more,
            next_cursor: more && boundary ? { time: boundary.time, id: boundary.id } : null,
        };
    });
}
