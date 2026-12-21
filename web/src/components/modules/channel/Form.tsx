import { ChannelType, type AutoGroupType, type Channel, type ChannelModelTypes, type ChannelRedactMode, type ChannelURLTestTarget, type ChannelWSMode, useFetchModel, useTestChannelURL } from '@/api/endpoints/channel';
import { customProxyURLError, ProxySelector } from '@/components/modules/proxy-pool/ProxySelector';
import {
    Select,
    SelectContent,
    SelectItem,
    SelectTrigger,
    SelectValue,
} from '@/components/ui/select';
import { Switch } from '@/components/ui/switch';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { toast } from '@/components/common/Toast';
import { useTranslations } from 'next-intl';
import { RedactModeSelect } from './RedactModeSelect';
import { TransportSwitch } from './TransportSwitch';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Gauge, GripVertical, Loader2, RefreshCw, X, Plus } from 'lucide-react';
import { DragDropContext, Draggable, Droppable, type DropResult } from '@hello-pangea/dnd';
import { cn } from '@/lib/utils';
import { CHANNEL_TYPE_OPTIONS, ModelBadge } from './ModelBadge';

export interface ChannelKeyFormItem {
    id?: number;
    enabled: boolean;
    channel_key: string;
    status_code?: number;
    last_use_time_stamp?: number;
    remark?: string;
}

export interface ChannelFormData {
    name: string;
    type: ChannelType;
    base_urls: Channel['base_urls'];
    custom_header: Channel['custom_header'];
    ws_mode: ChannelWSMode;
    redact_mode: ChannelRedactMode;
    request_zstd: boolean;
    upstream_keep_alive: boolean;
    proxy_mode: Channel['proxy_mode'];
    proxy_config_id: number | null;
    proxy_url: string;
    param_override: string;
    endpoint_path: string;
    model_list_path: string;
    keys: ChannelKeyFormItem[];
    model: string;
    custom_model: string;
    model_types: ChannelModelTypes;
    enabled: boolean;
    auto_sync: boolean;
    skip_health_probe: boolean;
    auto_group: AutoGroupType;
    match_regex: string;
    url_failover: boolean;
    allow_private_test: boolean;
}

export interface ChannelFormProps {
    formData: ChannelFormData;
    activeURLIndex?: number;
    onFormDataChange: (data: ChannelFormData) => void;
    onSubmit: (event: React.FormEvent<HTMLFormElement>) => void;
    isPending: boolean;
    submitText: string;
    pendingText: string;
    onCancel?: () => void;
    cancelText?: string;
    idPrefix?: string;
}

import {
    Accordion,
    AccordionContent,
    AccordionItem,
    AccordionTrigger,
} from "@/components/ui/accordion";

function validFailoverURLs(urls: Channel['base_urls']) {
    const seen = new Set<string>();
    for (const { url } of urls) {
        try {
            const raw = url.trim().replace(/##$/, '');
            if (!/^https?:\/\/[^/]/i.test(raw)) return false;
            const address = new URL(raw);
            if (address.port === '0' || address.username || address.password || address.hash) return false;
            seen.add(address.href.replace(/\/+$/, ''));
        } catch {
            return false;
        }
    }
    return seen.size >= 2 && seen.size === urls.length;
}

function URLTestButton({ target, index }: { target: ChannelURLTestTarget; index: number }) {
    const t = useTranslations('channel.form.urlTest');
    const test = useTestChannelURL();
    const result = test.data;
    const failed = test.isError || result?.success === false;
    const Icon = test.isPending ? Loader2 : test.isIdle ? Gauge : RefreshCw;
    let label = t('test');
    if (test.isPending) label = t('testing');
    else if (result?.success) label = result.duration_ms === 0 ? '<1 ms' : `${result.duration_ms} ms`;
    else if (result?.reason === 'private') label = t(target.allow_private_test ? 'useIP' : 'private');
    else if (result?.reason === 'blocked') label = t('blocked');
    else if (failed) label = result?.timeout ? t('timeout') : t('failed');

    return (
        <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={!target.url || test.isPending || (target.proxy_mode === 'pool' && !target.proxy_config_id) || !!customProxyURLError(target)}
            onClick={() => test.mutate(target)}
            title={t('hint')}
            aria-label={t('label', { index: index + 1, result: label })}
            className={cn('h-9 min-w-18 gap-1.5 rounded-xl text-xs tabular-nums',
                result?.success && 'text-emerald-700 dark:text-emerald-400', failed && 'text-destructive')}
        >
            <Icon className={cn('size-3.5', test.isPending && 'animate-spin')} />
            <span aria-live="polite">{label}</span>
        </Button>
    );
}

export function ChannelForm({
    formData,
    activeURLIndex = 0,
    onFormDataChange,
    onSubmit,
    isPending,
    submitText,
    pendingText,
    onCancel,
    cancelText,
    idPrefix = 'channel',
}: ChannelFormProps) {
    const t = useTranslations('channel.form');

    // Ensure the form always shows at least 1 row for base_urls / keys / custom_header.
    // This avoids "empty list" UI and also keeps URL + APIKEY layout consistent.
    useEffect(() => {
        if (!formData.base_urls || formData.base_urls.length === 0) {
            onFormDataChange({ ...formData, base_urls: [{ url: '', delay: 0 }] });
            return;
        }
        if (!formData.keys || formData.keys.length === 0) {
            onFormDataChange({ ...formData, keys: [{ enabled: true, channel_key: '' }] });
            return;
        }
        if (!formData.custom_header || formData.custom_header.length === 0) {
            onFormDataChange({ ...formData, custom_header: [{ header_key: '', header_value: '' }] });
        }
    }, [formData, onFormDataChange]);

    const autoModels = formData.model
        ? formData.model.split(',').map((m) => m.trim()).filter(Boolean)
        : [];
    const customModels = formData.custom_model
        ? formData.custom_model.split(',').map((m) => m.trim()).filter(Boolean)
        : [];
    const [inputValue, setInputValue] = useState('');
    const inputRef = useRef<HTMLInputElement>(null);
    // Keep drag handles and the per-URL test state attached to the same row.
    const [lineIds, setLineIds] = useState(() => Array.from({ length: Math.max(1, formData.base_urls.length) }, (_, i) => i));
    const nextLineId = useRef(lineIds.length);

    const fetchModel = useFetchModel();
    const testProxy = {
        proxy_mode: formData.proxy_mode,
        proxy_config_id: formData.proxy_mode === 'pool' ? formData.proxy_config_id : null,
        proxy_url: formData.proxy_mode === 'custom' ? formData.proxy_url.trim() : '',
    };
    const testOptions = { ...testProxy, allow_private_test: formData.allow_private_test };

    // 与后端 regexp2 的 ECMAScript 模式对齐：支持 (?i)(?s)(?m) 内联 flag。
    const matchRegexError = useMemo(() => {
        const pattern = formData.match_regex.trim();
        if (!pattern) return '';
        try {
            const inlineMatch = pattern.match(/^\(\?([ism]+)\)(.+)$/);
            if (inlineMatch) {
                const flags = inlineMatch[1].split('').filter((f) => 'ism'.includes(f)).join('');
                new RegExp(inlineMatch[2], flags);
            } else {
                new RegExp(pattern);
            }
            return '';
        } catch (e) {
            return (e as Error)?.message ?? 'Invalid regex';
        }
    }, [formData.match_regex]);

    const modelListPath = formData.model_list_path.trim();
    const invalidModelListPath = modelListPath !== '' && (
        !modelListPath.startsWith('/') || modelListPath.startsWith('//') || /[\s#\\]|%(?![\da-f]{2})/i.test(modelListPath)
    );
    const effectiveKey =
        formData.keys.find((k) => k.enabled && k.channel_key.trim())?.channel_key.trim() || '';

    // 渠道本身或任一模型走 OpenAI Response 时，Responses WS 模式才有意义
    const usesResponseType = formData.type === ChannelType.OpenAIResponse
        || Object.values(formData.model_types).includes(ChannelType.OpenAIResponse);

    const updateModels = (nextAuto: string[], nextCustom: string[]) => {
        const model = nextAuto.join(',');
        const custom_model = nextCustom.join(',');
        if (formData.model === model && formData.custom_model === custom_model) return;
        // 模型被移除时一并清掉它的单独类型，避免残留
        const kept = new Set([...nextAuto, ...nextCustom]);
        const model_types = Object.fromEntries(
            Object.entries(formData.model_types).filter(([name]) => kept.has(name)),
        );
        onFormDataChange({ ...formData, model, custom_model, model_types });
    };

    const handleModelTypeChange = (model: string, type: ChannelType | undefined) => {
        const model_types = { ...formData.model_types };
        if (type === undefined) {
            delete model_types[model];
        } else {
            model_types[model] = type;
        }
        onFormDataChange({ ...formData, model_types });
    };

    const handleRefreshModels = async () => {
        if (!formData.base_urls?.[0]?.url || !effectiveKey) return;
        fetchModel.mutate(
            {
                type: formData.type,
                base_urls: [formData.base_urls[activeURLIndex] ?? formData.base_urls[0]],
                keys: formData.keys
                    .filter((k) => k.channel_key.trim())
                    .map((k) => ({ enabled: k.enabled, channel_key: k.channel_key.trim() })),
                ...testProxy,
                model_list_path: modelListPath,
                match_regex: formData.match_regex.trim() || null,
                custom_header: formData.custom_header?.filter((h) => h.header_key.trim()) || [],
            },
            {
                onSuccess: (data) => {
                    if (data && data.length > 0) {
                        // 以上游返回为准：上游已下架的模型一并移除，只保留手动添加的自定义模型。
                        const nextAuto = Array.from(new Set(data.map((m) => m.trim()).filter(Boolean)));
                        updateModels(nextAuto, customModels);
                        toast.success(t('modelRefreshSuccess'));
                    } else {
                        toast.warning(t('modelRefreshEmpty'));
                    }
                },
                onError: (error) => {
                    const errorMessage = error instanceof Error ? error.message : String(error);
                    toast.error(t('modelRefreshFailed'), { description: errorMessage });
                },
            }
        );
    };

    const handleAddModel = (model: string) => {
        const trimmedModel = model.trim();
        if (trimmedModel && !customModels.includes(trimmedModel) && !autoModels.includes(trimmedModel)) {
            updateModels(autoModels, [...customModels, trimmedModel]);
        }
        setInputValue('');
    };

    const handleRemoveAutoModel = (model: string) => {
        updateModels(autoModels.filter(m => m !== model), customModels);
    };

    const handleRemoveCustomModel = (model: string) => {
        updateModels(autoModels, customModels.filter(m => m !== model));
    };

    const handleInputKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
        if (e.key === 'Enter') {
            e.preventDefault();
            if (inputValue.trim()) handleAddModel(inputValue);
        }
    };

    const handleUpdateKey = (idx: number, patch: Partial<ChannelKeyFormItem>) => {
        const next = formData.keys.map((k, i) => (i === idx ? { ...k, ...patch } : k));
        onFormDataChange({ ...formData, keys: next });
    };

    const handleRemoveKey = (idx: number) => {
        const curr = formData.keys ?? [];
        if (curr.length <= 1) return;
        const next = curr.filter((_, i) => i !== idx);
        onFormDataChange({ ...formData, keys: next });
    };

    const handleAddBaseUrl = (enabled = formData.url_failover) => {
        setLineIds([...lineIds, nextLineId.current++]);
        onFormDataChange({
            ...formData,
            url_failover: enabled,
            base_urls: [...(formData.base_urls ?? []), { url: '', delay: 0 }],
        });
    };

    const reorderURLs = ({ source, destination }: DropResult) => {
        if (!destination || source.index === destination.index) return;
        const next = [...formData.base_urls];
        const [moved] = next.splice(source.index, 1);
        next.splice(destination.index, 0, moved);
        const ids = [...lineIds];
        const [id] = ids.splice(source.index, 1);
        ids.splice(destination.index, 0, id);
        setLineIds(ids);
        onFormDataChange({ ...formData, base_urls: next });
    };

    const invalidLines = formData.url_failover && !validFailoverURLs(formData.base_urls);
    const invalidKey = formData.url_failover && (!effectiveKey || formData.keys.filter(k => k.enabled).length !== 1);

    const handleUpdateBaseUrl = (idx: number, patch: Partial<Channel['base_urls'][number]>) => {
        const next = (formData.base_urls ?? []).map((u, i) => (i === idx ? { ...u, ...patch } : u));
        onFormDataChange({ ...formData, base_urls: next });
    };

    const handleRemoveBaseUrl = (idx: number) => {
        const curr = formData.base_urls ?? [];
        if (curr.length <= 1) return;
        setLineIds(lineIds.filter((_, i) => i !== idx));
        onFormDataChange({ ...formData, url_failover: curr.length > 2 && formData.url_failover, base_urls: curr.filter((_, i) => i !== idx) });
    };

    const handleAddHeader = () => {
        onFormDataChange({
            ...formData,
            custom_header: [...(formData.custom_header ?? []), { header_key: '', header_value: '' }],
        });
    };

    const handleUpdateHeader = (idx: number, patch: Partial<Channel['custom_header'][number]>) => {
        const next = (formData.custom_header ?? []).map((h, i) => (i === idx ? { ...h, ...patch } : h));
        onFormDataChange({ ...formData, custom_header: next });
    };

    const handleRemoveHeader = (idx: number) => {
        const curr = formData.custom_header ?? [];
        if (curr.length <= 1) return;
        onFormDataChange({ ...formData, custom_header: curr.filter((_, i) => i !== idx) });
    };

    return (
        <form onSubmit={onSubmit} className="space-y-4 px-1">
            <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div className="space-y-2">
                    <label htmlFor={`${idPrefix}-name`} className="text-sm font-medium text-card-foreground">
                        {t('name')}
                    </label>
                    <Input
                        className='rounded-xl'
                        id={`${idPrefix}-name`}
                        type="text"
                        value={formData.name}
                        onChange={(event) => onFormDataChange({ ...formData, name: event.target.value })}
                        required
                    />
                </div>

                <div className="space-y-2">
                    <label htmlFor={`${idPrefix}-type`} className="text-sm font-medium text-card-foreground">
                        {t('type')}
                    </label>
                    <Select
                        value={String(formData.type)}
                        onValueChange={(value) => onFormDataChange({ ...formData, type: Number(value) as ChannelType })}
                    >
                        <SelectTrigger id={`${idPrefix}-type`} className="rounded-xl w-full border border-border px-4 py-2 text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
                            <SelectValue />
                        </SelectTrigger>
                        <SelectContent className='rounded-xl'>
                            {CHANNEL_TYPE_OPTIONS.map((option) => (
                                <SelectItem key={option.value} className='rounded-xl' value={String(option.value)}>{t(option.labelKey)}</SelectItem>
                            ))}
                        </SelectContent>
                    </Select>
                </div>
            </div>

            <div className="space-y-2">
                <div className="flex items-center justify-between">
                    <label className="text-sm font-medium text-card-foreground">
                        {t('baseUrls')} {formData.base_urls.length > 0 ? `(${formData.base_urls.length})` : ''}
                    </label>
                    <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        onClick={() => handleAddBaseUrl()}
                        className="h-6 px-2 text-xs text-muted-foreground/70 hover:text-muted-foreground hover:bg-transparent"
                    >
                        <Plus className="h-3 w-3 mr-1" />
                        {t('addBackup')}
                    </Button>
                </div>
                <DragDropContext onDragEnd={reorderURLs}>
                    <Droppable droppableId={`${idPrefix}-lines`}>
                        {drop => (
                            <div ref={drop.innerRef} {...drop.droppableProps}>
                                {formData.base_urls.map((u, idx) => {
                                    const label = idx ? t('backup', { index: idx }) : t('primary');
                                    const multiple = formData.base_urls.length > 1;
                                    return (
                                        <Draggable key={lineIds[idx]} draggableId={`${idPrefix}-line-${lineIds[idx]}`} index={idx} isDragDisabled={!multiple}>
                                            {(drag, state) => (
                                                <div ref={drag.innerRef} {...drag.draggableProps} className={cn('flex flex-wrap items-center gap-x-2 gap-y-1 rounded-xl py-1', state.isDragging && 'bg-card shadow-md')}>
                                                    <div {...drag.dragHandleProps} aria-label={multiple ? t('moveLine') : undefined} className="flex w-full items-center gap-1 text-xs text-muted-foreground sm:w-20">
                                                        {multiple && <GripVertical className="size-4" />}
                                                        <span>{label}</span>
                                                    </div>
                                                    <Input
                                                        id={`${idPrefix}-base-${idx}`}
                                                        aria-label={label}
                                                        type="url"
                                                        value={u.url}
                                                        onChange={(e) => handleUpdateBaseUrl(idx, { url: e.target.value, delay: 0 })}
                                                        placeholder={t('baseUrlUrl')}
                                                        required={idx === 0 || formData.url_failover}
                                                        className="rounded-xl flex-1"
                                                    />
                                                    <URLTestButton
                                                        key={JSON.stringify([u.url, testOptions])}
                                                        index={idx}
                                                        target={{ url: u.url.trim(), ...testOptions }}
                                                    />
                                                    {multiple && (
                                                        <Button
                                                            type="button"
                                                            variant="ghost"
                                                            size="sm"
                                                            onClick={() => handleRemoveBaseUrl(idx)}
                                                            className="h-8 w-8 p-0 rounded-xl text-muted-foreground hover:text-destructive hover:bg-transparent"
                                                            title={t('removeLine')}
                                                        >
                                                            <X className="h-4 w-4" />
                                                        </Button>
                                                    )}
                                                </div>
                                            )}
                                        </Draggable>
                                    );
                                })}
                                {drop.placeholder}
                            </div>
                        )}
                    </Droppable>
                </DragDropContext>
                <div className="rounded-xl bg-muted/40 px-3 py-2">
                    <label className="flex cursor-pointer items-center justify-between gap-2 text-sm font-medium">
                        {t('urlTest.allowPrivate')}
                        <Switch
                            aria-label={t('urlTest.allowPrivate')}
                            aria-describedby={`${idPrefix}-private-test-hint`}
                            checked={formData.allow_private_test}
                            onCheckedChange={checked => onFormDataChange({ ...formData, allow_private_test: checked })}
                        />
                    </label>
                    <p id={`${idPrefix}-private-test-hint`} className="mt-1 text-xs leading-relaxed text-muted-foreground">
                        {t('urlTest.privateHint')}
                    </p>
                </div>
                <div className="rounded-xl bg-muted/40 px-3 py-2">
                    <label className="flex cursor-pointer items-center justify-between gap-2 text-sm font-medium">
                        {t('failover')}
                        <Switch
                            aria-label={t('failover')}
                            checked={formData.url_failover}
                            onCheckedChange={checked => {
                                if (checked && formData.base_urls.length < 2) handleAddBaseUrl(true);
                                else onFormDataChange({ ...formData, url_failover: checked });
                            }}
                        />
                    </label>
                    <p className="mt-1 text-xs leading-relaxed text-muted-foreground">{t(formData.url_failover ? 'failoverOn' : 'failoverOff')}</p>
                    {invalidLines && <p className="mt-1 text-xs text-destructive">{t('failoverURLs')}</p>}
                </div>
            </div>

            <div className="space-y-2">
                <div className="flex items-center justify-between">
                    <label className="text-sm font-medium text-card-foreground">
                        {t('apiKey')}
                    </label>
                </div>
                {invalidKey && <p className="text-xs text-destructive">{t('failoverKey')}</p>}
                <div className="space-y-2">
                    {(formData.keys ?? []).map((k, idx) => (
                        <div key={k.id ?? `new-${idx}`} className="flex items-center gap-2">
                            <Input
                                type="text"
                                value={k.channel_key}
                                onChange={(e) => handleUpdateKey(idx, { channel_key: e.target.value })}
                                placeholder={t('apiKey')}
                                required={idx === 0}
                                className="rounded-xl flex-1"
                            />
                            <Input
                                type="text"
                                value={k.remark ?? ''}
                                onChange={(e) => handleUpdateKey(idx, { remark: e.target.value })}
                                placeholder={t('remark')}
                                className="rounded-xl w-32"
                            />
                            <Switch
                                checked={k.enabled}
                                onCheckedChange={(checked) => handleUpdateKey(idx, { enabled: checked })}
                            />
                            {formData.keys.length > 1 && <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                onClick={() => handleRemoveKey(idx)}
                                className="h-8 w-8 p-0 rounded-xl text-muted-foreground hover:text-destructive hover:bg-transparent disabled:opacity-40"
                                title="Remove"
                            >
                                <X className="h-4 w-4" />
                            </Button>}
                        </div>
                    ))}
                </div>
            </div>

            <div className="space-y-2">
                <div className="flex items-center justify-between">
                    <label className="text-sm font-medium text-card-foreground">{t('model')}</label>
                    <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        onClick={handleRefreshModels}
                        disabled={!formData.base_urls?.[0]?.url || !effectiveKey || !!matchRegexError || invalidModelListPath || fetchModel.isPending}
                        className="h-6 px-2 text-xs text-muted-foreground/50 hover:text-muted-foreground hover:bg-transparent"
                    >
                        <RefreshCw className={`h-3 w-3 mr-1 ${fetchModel.isPending ? 'animate-spin' : ''}`} />
                        {t('modelRefresh')}
                    </Button>
                </div>
                <input type="hidden" value={formData.model} required />

                <div className="relative">
                    <Input
                        ref={inputRef}
                        id={`${idPrefix}-model-custom`}
                        type="text"
                        value={inputValue}
                        onChange={(e) => setInputValue(e.target.value)}
                        onKeyDown={handleInputKeyDown}
                        placeholder={t('modelCustomPlaceholder')}
                        className="pr-10 rounded-xl"
                    />
                    {inputValue.trim() && !customModels.includes(inputValue.trim()) && !autoModels.includes(inputValue.trim()) && (
                        <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            onClick={() => handleAddModel(inputValue)}
                            className="absolute rounded-lg right-1 top-1/2 -translate-y-1/2 h-7 w-7 p-0 text-muted-foreground hover:bg-accent hover:text-accent-foreground transition-colors"
                            title={t('modelAdd')}
                        >
                            <Plus className="size-4" />
                        </Button>
                    )}
                </div>

                <div className="space-y-2">
                    <div className="flex items-center justify-between">
                        <label className="text-xs font-medium text-card-foreground">
                            {t('modelSelected')} {(autoModels.length + customModels.length) > 0 && `(${autoModels.length + customModels.length})`}
                        </label>
                        {(autoModels.length + customModels.length) > 0 && (
                            <Button
                                type="button"
                                variant="ghost"
                                size="sm"
                                onClick={() => {
                                    updateModels([], []);
                                }}
                                className="h-6 px-2 text-xs text-muted-foreground/50 hover:text-muted-foreground hover:bg-transparent"
                            >
                                {t('modelClearAll')}
                            </Button>
                        )}
                    </div>
                    <div className="rounded-xl border border-border bg-muted/30 p-2.5 max-h-40 min-h-12 overflow-y-auto">
                        {(autoModels.length + customModels.length) > 0 ? (
                            <div className="flex flex-wrap gap-1.5">
                                {autoModels.map((model) => (
                                    <ModelBadge
                                        key={model}
                                        model={model}
                                        custom={false}
                                        channelType={formData.type}
                                        modelType={formData.model_types[model]}
                                        onModelTypeChange={(type) => handleModelTypeChange(model, type)}
                                        onRemove={() => handleRemoveAutoModel(model)}
                                    />
                                ))}
                                {customModels.map((model) => (
                                    <ModelBadge
                                        key={model}
                                        model={model}
                                        custom
                                        channelType={formData.type}
                                        modelType={formData.model_types[model]}
                                        onModelTypeChange={(type) => handleModelTypeChange(model, type)}
                                        onRemove={() => handleRemoveCustomModel(model)}
                                    />
                                ))}
                            </div>
                        ) : (
                            <div className="flex items-center justify-center h-8 text-xs text-muted-foreground">
                                {t('modelNoSelected')}
                            </div>
                        )}
                    </div>
                    {(autoModels.length + customModels.length) > 0 && (
                        <p className="text-xs text-muted-foreground">{t('modelTypeHint')}</p>
                    )}
                </div>

                <div className="space-y-1.5">
                    <label htmlFor={`${idPrefix}-match-regex`} className="text-xs font-medium text-card-foreground">
                        {t('matchRegex')}
                    </label>
                    <Input
                        id={`${idPrefix}-match-regex`}
                        type="text"
                        value={formData.match_regex}
                        onChange={(e) => onFormDataChange({ ...formData, match_regex: e.target.value })}
                        placeholder={t('matchRegexPlaceholder')}
                        aria-invalid={!!matchRegexError}
                        className="rounded-xl"
                    />
                    {matchRegexError ? (
                        <p className="text-xs text-destructive">
                            {t('matchRegexInvalid')}: {matchRegexError}
                        </p>
                    ) : (
                        <p className="text-xs text-muted-foreground">{t('matchRegexHint')}</p>
                    )}
                </div>
            </div>

            <div className="rounded-xl border bg-card p-4">
                <ProxySelector
                    value={{ proxy_mode: formData.proxy_mode, proxy_config_id: formData.proxy_config_id, proxy_url: formData.proxy_url }}
                    onChange={(next) => onFormDataChange({
                        ...formData,
                        proxy_mode: next.proxy_mode as Channel['proxy_mode'],
                        proxy_config_id: next.proxy_config_id ?? null,
                        proxy_url: next.proxy_url ?? '',
                    })}
                    allowCustom
                />
            </div>

            <RedactModeSelect
                value={formData.redact_mode}
                onChange={(redact_mode) => onFormDataChange({ ...formData, redact_mode })}
            />

            <Accordion type="single" collapsible className="w-full border rounded-xl bg-card">
                <AccordionItem value="advanced" className="border-none">
                    <AccordionTrigger className="text-sm font-medium text-card-foreground py-3 px-4 hover:no-underline hover:bg-muted/30 rounded-xl transition-colors">
                        {t('advanced')}
                    </AccordionTrigger>
                    <AccordionContent className="pt-4 px-4 pb-4 space-y-4 border-t">
                        <TransportSwitch
                            setting="requestZstd"
                            checked={formData.request_zstd}
                            onChange={(request_zstd) => onFormDataChange({ ...formData, request_zstd })}
                        />
                        <TransportSwitch
                            setting="upstreamKeepAlive"
                            checked={formData.upstream_keep_alive}
                            onChange={(upstream_keep_alive) => onFormDataChange({ ...formData, upstream_keep_alive })}
                        />
                        <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                            {usesResponseType ? (
                                <div className="space-y-2">
                                    <label htmlFor={`${idPrefix}-ws-mode`} className="text-sm font-medium text-card-foreground">
                                        {t('wsMode')}
                                    </label>
                                    <Select
                                        value={formData.ws_mode === 'passthrough' ? 'transform' : (formData.ws_mode ?? 'inherit')}
                                        onValueChange={(value) => onFormDataChange({ ...formData, ws_mode: value as ChannelWSMode })}
                                    >
                                        <SelectTrigger id={`${idPrefix}-ws-mode`} className="rounded-xl w-full border border-border px-4 py-2 text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
                                            <SelectValue />
                                        </SelectTrigger>
                                        <SelectContent className='rounded-xl'>
                                            <SelectItem className='rounded-xl' value="inherit">{t('wsModeInherit')}</SelectItem>
                                            <SelectItem className='rounded-xl' value="transform">{t('wsModeTransform')}</SelectItem>
                                            <SelectItem className='rounded-xl' value="off">{t('wsModeOff')}</SelectItem>
                                        </SelectContent>
                                    </Select>
                                </div>
                            ) : null}

                        </div>

                        <div className="space-y-2">
                            <div className="flex items-center justify-between">
                                <label className="text-sm font-medium text-card-foreground">
                                    {t('customHeader')} {formData.custom_header.length > 0 ? `(${formData.custom_header.length})` : ''}
                                </label>
                                <Button
                                    type="button"
                                    variant="ghost"
                                    size="sm"
                                    onClick={handleAddHeader}
                                    className="h-6 px-2 text-xs text-muted-foreground/70 hover:text-muted-foreground hover:bg-transparent"
                                >
                                    <Plus className="h-3 w-3 mr-1" />
                                    {t('customHeaderAdd')}
                                </Button>
                            </div>
                            <div className="space-y-2">
                                {(formData.custom_header ?? []).map((h, idx) => (
                                    <div key={`hdr-${idx}`} className="flex items-center gap-2">
                                        <Input
                                            type="text"
                                            value={h.header_key}
                                            onChange={(e) => handleUpdateHeader(idx, { header_key: e.target.value })}
                                            placeholder={t('customHeaderKey')}
                                            className="rounded-xl flex-1"
                                        />
                                        <Input
                                            type="text"
                                            value={h.header_value}
                                            onChange={(e) => handleUpdateHeader(idx, { header_value: e.target.value })}
                                            placeholder={t('customHeaderValue')}
                                            className="rounded-xl flex-1"
                                        />
                                        <Button
                                            type="button"
                                            variant="ghost"
                                            size="sm"
                                            onClick={() => handleRemoveHeader(idx)}
                                            disabled={(formData.custom_header ?? []).length <= 1}
                                            className="h-8 w-8 p-0 rounded-xl text-muted-foreground hover:text-destructive hover:bg-transparent disabled:opacity-40"
                                            title="Remove"
                                        >
                                            <X className="h-4 w-4" />
                                        </Button>
                                    </div>
                                ))}
                            </div>
                        </div>

                        <div className="space-y-2">
                            <label htmlFor={`${idPrefix}-endpoint-path`} className="text-sm font-medium text-card-foreground">
                                {t('endpointPath')}
                            </label>
                            <Input
                                id={`${idPrefix}-endpoint-path`}
                                type="text"
                                value={formData.endpoint_path}
                                onChange={(e) => onFormDataChange({ ...formData, endpoint_path: e.target.value })}
                                placeholder={t('endpointPathPlaceholder')}
                                className="rounded-xl"
                            />
                            <p className="text-xs text-muted-foreground">{t('endpointPathHint')}</p>
                        </div>

                        <div className="space-y-2">
                            <label htmlFor={`${idPrefix}-model-list-path`} className="text-sm font-medium text-card-foreground">
                                {t('modelListPath')}
                            </label>
                            <Input
                                id={`${idPrefix}-model-list-path`}
                                type="text"
                                value={formData.model_list_path}
                                onChange={(event) => onFormDataChange({ ...formData, model_list_path: event.target.value })}
                                placeholder={t('modelListPathPlaceholder')}
                                aria-invalid={invalidModelListPath}
                                aria-describedby={`${idPrefix}-model-list-path-hint`}
                                maxLength={2048}
                                className="rounded-xl"
                            />
                            <p id={`${idPrefix}-model-list-path-hint`} className={invalidModelListPath ? 'text-xs text-destructive' : 'text-xs text-muted-foreground'}>
                                {invalidModelListPath ? t('modelListPathInvalid') : t('modelListPathHint')}
                            </p>
                        </div>

                        <div className="space-y-2">
                            <label htmlFor={`${idPrefix}-param-override`} className="text-sm font-medium text-card-foreground">
                                {t('paramOverride')}
                            </label>
                            <textarea
                                id={`${idPrefix}-param-override`}
                                value={formData.param_override}
                                onChange={(e) => onFormDataChange({ ...formData, param_override: e.target.value })}
                                placeholder={t('paramOverridePlaceholder')}
                                className="min-h-28 w-full rounded-xl border border-border bg-background px-3 py-2 text-sm text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                            />
                        </div>
                    </AccordionContent>
                </AccordionItem>
            </Accordion>

            <div className="flex flex-wrap items-center justify-between gap-4 p-4 rounded-xl bg-muted/20 border border-border/50">
                <label className="flex items-center gap-2 cursor-pointer">
                    <Switch
                        checked={formData.enabled}
                        onCheckedChange={(checked) => onFormDataChange({ ...formData, enabled: checked })}
                    />
                    <span className="text-sm font-medium text-card-foreground">{t('enabled')}</span>
                </label>
                <div className="flex items-center gap-6">
                    <label className="flex items-center gap-2 cursor-pointer">
                        <Switch
                            checked={formData.auto_sync}
                            onCheckedChange={(checked) => onFormDataChange({ ...formData, auto_sync: checked })}
                        />
                        <span className="text-sm text-card-foreground">{t('autoSync')}</span>
                    </label>
                    <label className="flex items-center gap-2 cursor-pointer">
                        <Switch
                            checked={formData.skip_health_probe}
                            onCheckedChange={(checked) => onFormDataChange({ ...formData, skip_health_probe: checked })}
                        />
                        <span className="text-sm text-card-foreground">{t('skipHealthProbe')}</span>
                    </label>
                </div>
            </div>

            <div className={`flex flex-col gap-3 pt-2 ${onCancel ? 'sm:flex-row' : ''}`}>
                {onCancel && cancelText && (
                    <Button
                        type="button"
                        variant="secondary"
                        onClick={onCancel}
                        className="w-full sm:flex-1 rounded-2xl h-12"
                    >
                        {cancelText}
                    </Button>
                )}
                <Button
                    type="submit"
                    disabled={isPending || invalidModelListPath || invalidLines || invalidKey}
                    className="w-full sm:flex-1 rounded-2xl h-12"
                >
                    {isPending ? pendingText : submitText}
                </Button>
            </div>
        </form>
    );
}
