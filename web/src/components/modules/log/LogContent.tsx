'use client';

import { memo, useEffect, useMemo, useState } from 'react';
import { ChevronDown, ChevronRight, Copy } from 'lucide-react';
import { useTranslations } from 'next-intl';
import ReactMarkdown, { type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import { toast } from '@/components/common/Toast';
import { getLogPreview, requestPreviewMarker, textBoundary, type ContentPreview, type LogContentKind } from './content-preview';

type JsonValue = null | boolean | number | string | JsonValue[] | { [key: string]: JsonValue };

const ITEMS_PER_PAGE = 25;
const TEXT_PER_PAGE = 8000;
const TEXT_PREVIEW_LENGTH = 100;
const CONTENT_PARSE_DELAY = 320;
const actionClass = 'rounded px-1.5 py-0.5 text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-2 disabled:opacity-40';

type ParsedContent = {
    source: string;
    isJson: boolean;
    value: JsonValue;
};

type IdleWindow = Window & {
    requestIdleCallback?: (callback: IdleRequestCallback, options?: IdleRequestOptions) => number;
    cancelIdleCallback?: (handle: number) => void;
};

// Let the morphing dialog finish its first frames before parsing a large payload.
function scheduleContentParse(work: () => void) {
    const idleWindow = window as IdleWindow;
    let idleId: number | null = null;
    const delayId = window.setTimeout(() => {
        if (idleWindow.requestIdleCallback) {
            idleId = idleWindow.requestIdleCallback(work, { timeout: 600 });
        } else {
            work();
        }
    }, CONTENT_PARSE_DELAY);

    return () => {
        window.clearTimeout(delayId);
        if (idleId !== null) idleWindow.cancelIdleCallback?.(idleId);
    };
}

async function copyText(text: string) {
    try {
        await navigator.clipboard.writeText(text);
        return;
    } catch {
        // 局域网 HTTP 页面没有 Clipboard API，沿用原查看器的复制兜底。
        const active = document.activeElement as HTMLElement | null;
        const textarea = document.createElement('textarea');
        textarea.value = text;
        textarea.style.cssText = 'position:fixed;opacity:0;pointer-events:none';
        document.body.appendChild(textarea);
        try {
            textarea.select();
            if (!document.execCommand('copy')) throw new Error('Copy failed');
        } finally {
            textarea.remove();
            active?.focus({ preventScroll: true });
        }
    }
}

function ContentPager({ page, pages, onChange }: { page: number; pages: number; onChange: (page: number) => void }) {
    const t = useTranslations('log.content');
    if (pages <= 1) return null;
    return (
        <div className="flex flex-wrap items-center gap-2 py-1 font-sans text-xs">
            <button type="button" className={actionClass} disabled={page === 0} onClick={() => onChange(page - 1)}>{t('previous')}</button>
            <span className="text-muted-foreground tabular-nums">{t('page', { current: page + 1, total: pages })}</span>
            <button type="button" className={actionClass} disabled={page === pages - 1} onClick={() => onChange(page + 1)}>{t('next')}</button>
        </div>
    );
}

function CopyValue({ value, raw = false, label }: { value: JsonValue; raw?: boolean; label?: string }) {
    const t = useTranslations('log.content');
    const copy = useTranslations('common.copy');
    return (
        <button
            type="button"
            className={`${actionClass} shrink-0 opacity-0 group-hover/line:opacity-100 focus:opacity-100 [@media(hover:none)]:opacity-100`}
            aria-label={label ?? t('copyFull')}
            title={label ?? t('copyFull')}
            onClick={async () => {
                try {
                    // 仅点击时序列化；悬停用 CSS，不广播整棵树的 React 状态。
                    await copyText(raw && typeof value === 'string' ? value : JSON.stringify(value, null, 2));
                    toast.success(copy('success'));
                } catch {
                    toast.error(copy('failed'));
                }
            }}
        >
            <Copy className="size-3.5" />
        </button>
    );
}

const markdownComponents: Components = {
    h1: ({ children }) => <h1 className="mb-3 mt-5 text-lg font-semibold leading-snug first:mt-0">{children}</h1>,
    h2: ({ children }) => <h2 className="mb-2 mt-4 text-base font-semibold leading-snug first:mt-0">{children}</h2>,
    h3: ({ children }) => <h3 className="mb-2 mt-3 text-sm font-semibold leading-snug first:mt-0">{children}</h3>,
    p: ({ children }) => <p className="my-2 whitespace-pre-wrap leading-relaxed first:mt-0 last:mb-0">{children}</p>,
    ul: ({ children }) => <ul className="my-2 list-disc space-y-1 pl-6">{children}</ul>,
    ol: ({ children, start }) => <ol start={start} className="my-2 list-decimal space-y-1 pl-6">{children}</ol>,
    li: ({ children }) => <li className="pl-1">{children}</li>,
    blockquote: ({ children }) => <blockquote className="my-3 border-l-2 border-border pl-3 text-muted-foreground">{children}</blockquote>,
    hr: () => <hr className="my-4 border-border" />,
    a: ({ href, children }) => (
        <a href={href} target="_blank" rel="noopener noreferrer" className="text-primary underline underline-offset-2">
            {children}
        </a>
    ),
    img: ({ alt }) => alt ? <span className="italic text-muted-foreground">[{alt}]</span> : null,
    table: ({ children }) => (
        <div className="my-3 max-w-full overflow-x-auto">
            <table className="w-full border-collapse text-left text-xs">{children}</table>
        </div>
    ),
    th: ({ children }) => <th className="border border-border bg-muted px-2 py-1 font-semibold">{children}</th>,
    td: ({ children }) => <td className="border border-border px-2 py-1 align-top">{children}</td>,
    pre: ({ children }) => <pre className="my-3 max-w-full overflow-x-auto rounded-lg bg-muted p-3 text-xs leading-relaxed [&>code]:p-0">{children}</pre>,
    code: ({ children }) => <code className="rounded bg-muted px-1 py-0.5 font-mono text-[0.95em]">{children}</code>,
};

const MarkdownPreview = memo(function MarkdownPreview({ text }: { text: string }) {
    return (
        <div className="max-w-full font-sans text-sm leading-relaxed text-foreground [overflow-wrap:anywhere]">
            <ReactMarkdown remarkPlugins={[remarkGfm]} components={markdownComponents}>
                {text}
            </ReactMarkdown>
        </div>
    );
});

function RequestPreview({ text, gap, rawText = text }: ContentPreview) {
    const t = useTranslations('log.content');
    const [raw, setRaw] = useState(false);
    const displayedText = raw ? rawText : text;
    return (
        <section className="min-w-0">
            <div className="group/line mb-2 flex items-center gap-2 font-sans text-xs text-muted-foreground">
                <span className="mr-auto">{t('latestInput')}</span>
                <button type="button" className={actionClass} onClick={() => setRaw(!raw)}>
                    {raw ? t('showPreview') : t('showRaw')}
                </button>
                {displayedText && <CopyValue value={displayedText} raw label={t(raw ? 'copyRaw' : 'copyPreview')} />}
            </div>
            {raw && <pre className="whitespace-pre-wrap font-mono text-sm leading-relaxed text-foreground [overflow-wrap:anywhere]">{rawText}</pre>}
            {!raw && !text && <p className="text-xs text-muted-foreground">{t('noText')}</p>}
            {!raw && text && gap < 0 && <MarkdownPreview text={text} />}
            {/* 分开渲染，避免前半段未闭合的代码块吞掉末尾提问。 */}
            {!raw && gap >= 0 && (
                <>
                    <MarkdownPreview text={text.slice(0, gap)} />
                    <p className="my-4 border-y border-dashed border-border py-2 text-center text-xs text-muted-foreground">{t('inputOmitted')}</p>
                    <MarkdownPreview text={text.slice(gap + requestPreviewMarker.length)} />
                </>
            )}
        </section>
    );
}

const TextValue = memo(function TextValue({ text, plain = false }: { text: string; plain?: boolean }) {
    const t = useTranslations('log.content');
    const [expanded, setExpanded] = useState(plain);
    const [requestedPage, setPage] = useState(0);
    const pages = Math.max(1, Math.ceil(text.length / TEXT_PER_PAGE));
    const page = Math.min(requestedPage, pages - 1);
    const long = text.length > TEXT_PREVIEW_LENGTH;
    const start = textBoundary(text, page * TEXT_PER_PAGE);
    const end = textBoundary(text, Math.min(text.length, (page + 1) * TEXT_PER_PAGE));

    if (!long) return <span className="whitespace-pre-wrap break-all text-blue-600 dark:text-blue-300">{plain ? text : JSON.stringify(text)}</span>;

    return (
        <div className="min-w-0 flex-1">
            {!plain && (
                <button type="button" className="max-w-full text-left text-blue-600 dark:text-blue-300 break-all" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
                    {expanded ? t('collapseText') : `${JSON.stringify(text.slice(0, textBoundary(text, TEXT_PREVIEW_LENGTH)))}… ${t('expandText')}`}
                </button>
            )}
            {expanded && (
                <div className="min-w-0">
                    <ContentPager page={page} pages={pages} onChange={setPage} />
                    <pre className="m-0 whitespace-pre-wrap break-all font-mono leading-relaxed text-blue-600 dark:text-blue-300">{text.slice(start, end)}</pre>
                </div>
            )}
        </div>
    );
});

const JsonNode = memo(function JsonNode({ value, name, depth = 0 }: { value: JsonValue; name?: string | number; depth?: number }) {
    const t = useTranslations('log.content');
    const [expanded, setExpanded] = useState(depth === 0);
    const [requestedPage, setPage] = useState(0);
    const container = value !== null && typeof value === 'object';
    const array = Array.isArray(value);
    // 数组只生成当前页索引；折叠对象不创建后代组件。
    const keys = useMemo(() => container && !array ? Object.keys(value) : [], [array, container, value]);
    const count = array ? value.length : keys.length;
    const pages = Math.max(1, Math.ceil(count / ITEMS_PER_PAGE));
    const page = Math.min(requestedPage, pages - 1);
    const from = page * ITEMS_PER_PAGE;
    const visibleKeys = array
        ? Array.from({ length: Math.min(ITEMS_PER_PAGE, count - from) }, (_, i) => from + i)
        : keys.slice(from, from + ITEMS_PER_PAGE);
    const label = name === undefined ? '' : typeof name === 'number' ? `${name}: ` : `${JSON.stringify(name.length > 100 ? `${name.slice(0, 100)}…` : name)}: `;

    return (
        <div className="min-w-0 font-mono text-xs leading-6" data-log-node>
            <div className="group/line flex min-w-0 items-start gap-1">
                {container ? (
                    <button type="button" className="flex min-w-0 items-start gap-1 text-left break-all" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
                        {expanded ? <ChevronDown className="mt-1 size-3.5 shrink-0" /> : <ChevronRight className="mt-1 size-3.5 shrink-0" />}
                        <span><span className="text-violet-600 dark:text-violet-300">{label}</span>{array ? '[' : '{'}<span className="mx-1 text-muted-foreground">{t('items', { count })}</span>{expanded ? '' : array ? ']' : '}'}</span>
                    </button>
                ) : (
                    <div className="flex min-w-0 flex-1 flex-wrap items-start gap-x-1 pl-4">
                        {label && <span className="break-all text-violet-600 dark:text-violet-300">{label}</span>}
                        {typeof value === 'string' ? <TextValue text={value} /> : <span className="text-amber-700 dark:text-amber-300">{String(value)}</span>}
                    </div>
                )}
                <CopyValue value={value} raw={typeof value === 'string'} />
            </div>
            {container && expanded && (
                <div className="ml-2 min-w-0 border-l border-border pl-3">
                    <ContentPager page={page} pages={pages} onChange={setPage} />
                    {visibleKeys.map((key) => (
                        <JsonNode key={key} name={key} value={array ? value[Number(key)] : (value as Record<string, JsonValue>)[String(key)]} depth={depth + 1} />
                    ))}
                </div>
            )}
            {container && expanded && <div className="pl-4 text-muted-foreground">{array ? ']' : '}'}</div>}
        </div>
    );
});

type LogContentProps = {
    content: string | undefined;
    kind: LogContentKind;
    requestPreview?: string;
    requestPreviewGapBytes?: number;
    fallbackText: string;
    isLoading?: boolean;
};

export const LogContent = memo(function LogContent({ content, kind, requestPreview, requestPreviewGapBytes, fallbackText, isLoading }: LogContentProps) {
    const t = useTranslations('log.content');
    const [detailsOpen, setDetailsOpen] = useState(false);
    const [parsed, setParsed] = useState<ParsedContent>();

    useEffect(() => {
        if (!content) return;

        let cancelled = false;
        const cancel = scheduleContentParse(() => {
            if (cancelled) return;
            try {
                const value = JSON.parse(content) as JsonValue;
                setParsed({ source: content, isJson: true, value });
            } catch {
                setParsed({ source: content, isJson: false, value: content });
            }
        });

        return () => {
            cancelled = true;
            cancel();
        };
    }, [content]);

    const current = parsed?.source === content ? parsed : undefined;
    const preview = useMemo(
        () => getLogPreview(current?.value, kind, requestPreview, requestPreviewGapBytes),
        [current, kind, requestPreview, requestPreviewGapBytes],
    );
    const hasPreview = Boolean(preview.text || preview.rawText);
    if (!current && !hasPreview) {
        return <div className="p-4 text-xs text-muted-foreground">{content || isLoading ? t('loading') : fallbackText}</div>;
    }

    return (
        <div className="min-w-0 p-4 [contain:layout_paint]">
            {current && (
                <div className="mb-3 border-b border-border pb-3">
                    <div className="group/line flex items-center justify-between gap-2 text-xs">
                        <button type="button" className="flex items-center gap-1 py-1" aria-expanded={detailsOpen} onClick={() => setDetailsOpen(!detailsOpen)}>
                            {detailsOpen ? <ChevronDown className="size-3.5" /> : <ChevronRight className="size-3.5" />}
                            {t('details')}
                        </button>
                        <CopyValue value={current.source} raw />
                    </div>
                    {detailsOpen && (current.isJson ? <JsonNode value={current.value} /> : <TextValue text={current.source} plain />)}
                </div>
            )}
            {kind === 'request' && hasPreview ? <RequestPreview {...preview} /> : (
                <>
                    <div className="group/line mb-2 flex items-center justify-between gap-2 font-sans text-xs text-muted-foreground">
                        <span>{t(kind === 'request' ? 'latestInput' : 'latestOutput')}</span>
                        {preview.text && <CopyValue value={preview.text} raw />}
                    </div>
                    {preview.text ? <div className="text-sm"><TextValue text={preview.text} plain /></div> : <p className="text-xs text-muted-foreground">{t('noText')}</p>}
                </>
            )}
        </div>
    );
});
