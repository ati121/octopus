'use client';

import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslations } from 'next-intl';
import { Play, Plus, ShieldAlert, ShieldCheck, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Switch } from '@/components/ui/switch';
import { Badge } from '@/components/ui/badge';
import {
    Select,
    SelectContent,
    SelectItem,
    SelectTrigger,
    SelectValue,
} from '@/components/ui/select';
import { MorphingDialogClose, MorphingDialogTitle, useMorphingDialog } from '@/components/ui/morphing-dialog';
import { toast } from '@/components/common/Toast';
import {
    SettingKey,
    useRedactPreview,
    useSaveRedactSettings,
    useSettingList,
    type RedactCustomRule,
    type RedactPreviewResponse,
} from '@/api/endpoints/setting';
import type { ApiError } from '@/api/types';

const SECRET_KINDS = ['API_KEY', 'TOKEN', 'PRIVATE_KEY', 'PASSWORD', 'SECRET'] as const;
const PERSONAL_KINDS = ['EMAIL', 'PHONE', 'BANK_CARD', 'ID_CARD'] as const;
// The engine uses category IDs for switches and hit kinds for actions.
const OPTIONAL_PERSONAL = [
    ['ssn', 'SSN', true], ['passport', 'PASSPORT', true], ['iban', 'IBAN', true],
    ['birthday', 'BIRTHDAY', true], ['mac', 'MAC', true], ['serial', 'SERIAL', true],
    ['uscc', 'USCC', false], ['home', 'USERNAME', false], ['userhost', 'HOSTNAME', false],
    ['ip', 'IP', false], ['bucket', 'BUCKET', false],
] as const;

const TEXTAREA_CLASS =
    'min-h-20 w-full rounded-xl border border-border bg-background px-3 py-2 font-mono text-xs text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring';

function findSetting(settings: { key: string; value: string }[] | undefined, key: string): string {
    return settings?.find((s) => s.key === key)?.value ?? '';
}

function parseBool(raw: string, fallback: boolean): boolean {
    if (raw === 'true') return true;
    if (raw === 'false') return false;
    return fallback;
}

function parseStringArray(raw: string): string[] {
    try {
        const parsed = JSON.parse(raw || '[]') as unknown;
        if (!Array.isArray(parsed)) return [];
        return parsed.filter((v): v is string => typeof v === 'string');
    } catch {
        return [];
    }
}

function parseKindsMap(raw: string): Record<string, boolean> {
    try {
        const parsed = JSON.parse(raw || '{}') as unknown;
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
        const out: Record<string, boolean> = {};
        for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
            if (typeof v === 'boolean') out[k] = v;
        }
        return out;
    } catch {
        return {};
    }
}

function parseActionsMap(raw: string): Record<string, string> {
    try {
        const parsed = JSON.parse(raw || '{}') as unknown;
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
        const out: Record<string, string> = {};
        for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
            if (typeof v === 'string') out[k] = v;
        }
        return out;
    } catch {
        return {};
    }
}

function parseCustomRules(raw: string): RedactCustomRule[] {
    try {
        const parsed = JSON.parse(raw || '[]') as unknown;
        if (!Array.isArray(parsed)) return [];
        return parsed
            .filter((item): item is RedactCustomRule => !!item && typeof item === 'object')
            .map((item) => ({
                kind: typeof item.kind === 'string' ? item.kind : '',
                pattern: typeof item.pattern === 'string' ? item.pattern : '',
            }));
    } catch {
        return [];
    }
}

function splitLines(text: string): string[] {
    return text
        .split(/\r?\n/)
        .map((line) => line.trim())
        .filter(Boolean);
}

export function PrivacyDialogContent() {
    const t = useTranslations('setting.privacy');
    const tSetting = useTranslations('setting');
    const { setIsOpen } = useMorphingDialog();
    const { data: settings } = useSettingList();
    const setSettings = useSaveRedactSettings();
    const redactPreview = useRedactPreview();

    const [enabled, setEnabled] = useState(false);
    const [secrets, setSecrets] = useState(true);
    const [personal, setPersonal] = useState(false);
    const [placeholderNote, setPlaceholderNote] = useState(true);
    const [kinds, setKinds] = useState<Record<string, boolean>>({});
    const [actions, setActions] = useState<Record<string, string>>({});
    const [wordsText, setWordsText] = useState('');
    const [wordsAnyCase, setWordsAnyCase] = useState(false);
    const [wordsWhole, setWordsWhole] = useState(false);
    const [allowText, setAllowText] = useState('');
    const [rules, setRules] = useState<RedactCustomRule[]>([]);
    const [previewInput, setPreviewInput] = useState('');
    const [previewResult, setPreviewResult] = useState<RedactPreviewResponse | null>(null);
    const [saving, setSaving] = useState(false);

    const initialized = useRef(false);

    useEffect(() => {
        if (initialized.current || !settings) return;
        initialized.current = true;
        queueMicrotask(() => {
            setEnabled(parseBool(findSetting(settings, SettingKey.RedactEnabled), false));
            setSecrets(parseBool(findSetting(settings, SettingKey.RedactSecrets), true));
            setPersonal(parseBool(findSetting(settings, SettingKey.RedactPersonal), false));
            setPlaceholderNote(parseBool(findSetting(settings, SettingKey.RedactPlaceholderNote), true));
            setKinds(parseKindsMap(findSetting(settings, SettingKey.RedactKinds)));
            setActions(parseActionsMap(findSetting(settings, SettingKey.RedactActions)));
            setWordsText(parseStringArray(findSetting(settings, SettingKey.RedactWords)).join('\n'));
            setWordsAnyCase(parseBool(findSetting(settings, SettingKey.RedactWordsAnyCase), false));
            setWordsWhole(parseBool(findSetting(settings, SettingKey.RedactWordsWhole), false));
            setAllowText(parseStringArray(findSetting(settings, SettingKey.RedactAllow)).join('\n'));
            setRules(parseCustomRules(findSetting(settings, SettingKey.RedactRules)));
        });
    }, [settings]);

    const isKindEnabled = useCallback(
        (kind: string, defaultOn: boolean) => {
            if (Object.prototype.hasOwnProperty.call(kinds, kind)) {
                return kinds[kind];
            }
            return defaultOn;
        },
        [kinds],
    );

    const toggleKind = useCallback((kind: string, next: boolean) => {
        setKinds((prev) => ({ ...prev, [kind]: next }));
    }, []);

    const setKindAction = useCallback((kind: string, next: string) => {
        setActions((prev) => {
            const copy = { ...prev };
            if (next === 'mask') {
                delete copy[kind];
            } else {
                copy[kind] = next;
            }
            return copy;
        });
    }, []);

    const cleanRules = useCallback(
        () =>
            rules
                .map((r) => ({ kind: r.kind.trim().toUpperCase(), pattern: r.pattern.trim() }))
                .filter((r) => r.kind || r.pattern),
        [rules],
    );

    const handlePreview = async () => {
        if (!previewInput.trim()) return;
        try {
            const res = await redactPreview.mutateAsync({
                text: previewInput,
                secrets,
                personal,
                kinds,
                words: splitLines(wordsText),
                words_any_case: wordsAnyCase,
                words_whole: wordsWhole,
                rules: cleanRules(),
                allow: splitLines(allowText),
                actions,
            });
            setPreviewResult(res);
        } catch (err) {
            const apiErr = err as ApiError;
            toast.error(apiErr.message || t('previewFailed'));
        }
    };

    const handleSave = async () => {
        const cleanedRules = cleanRules();
        for (const r of cleanedRules) {
            if (!r.kind || !r.pattern) {
                toast.error(t('ruleIncomplete'));
                return;
            }
        }

        const updates: Array<{ key: string; value: string }> = [
            { key: SettingKey.RedactEnabled, value: enabled ? 'true' : 'false' },
            { key: SettingKey.RedactSecrets, value: secrets ? 'true' : 'false' },
            { key: SettingKey.RedactPersonal, value: personal ? 'true' : 'false' },
            { key: SettingKey.RedactPlaceholderNote, value: placeholderNote ? 'true' : 'false' },
            { key: SettingKey.RedactKinds, value: JSON.stringify(kinds) },
            { key: SettingKey.RedactActions, value: JSON.stringify(actions) },
            { key: SettingKey.RedactWords, value: JSON.stringify(splitLines(wordsText)) },
            { key: SettingKey.RedactWordsAnyCase, value: wordsAnyCase ? 'true' : 'false' },
            { key: SettingKey.RedactWordsWhole, value: wordsWhole ? 'true' : 'false' },
            { key: SettingKey.RedactAllow, value: JSON.stringify(splitLines(allowText)) },
            { key: SettingKey.RedactRules, value: JSON.stringify(cleanedRules) },
        ];

        const changed = updates.filter((u) => findSetting(settings, u.key) !== u.value);
        if (changed.length === 0) {
            setIsOpen(false);
            return;
        }

        setSaving(true);
        try {
            await setSettings.mutateAsync(changed);
            toast.success(tSetting('saved'));
            setIsOpen(false);
        } catch (err) {
            const apiErr = err as ApiError;
            toast.error(apiErr.message || tSetting('saveFailed'));
        } finally {
            setSaving(false);
        }
    };

    const renderKindRow = (kind: string, groupEnabled: boolean, category?: string, defaultOn = true) => {
        const checked = groupEnabled && (!category || isKindEnabled(category, defaultOn));
        const action = actions[kind] || 'mask';
        return (
            <div key={kind} className="flex items-center justify-between gap-2 rounded-xl border border-border/60 bg-background/60 px-3 py-2">
                <div className="flex items-center gap-2 min-w-0">
                    {category && (
                        <Switch aria-label={t(`kinds.${kind}`)} disabled={!groupEnabled} checked={checked} onCheckedChange={(v) => toggleKind(category, v)} />
                    )}
                    <span className="truncate text-xs text-foreground" title={kind}>{t(`kinds.${kind}`)}</span>
                </div>
                <Select value={action} onValueChange={(v) => setKindAction(kind, v)} disabled={!checked}>
                    <SelectTrigger aria-label={t(`kinds.${kind}`)} className="h-7 w-28 rounded-lg text-xs">
                        <SelectValue />
                    </SelectTrigger>
                    <SelectContent className="rounded-xl">
                        <SelectItem value="mask">{t('actionMask')}</SelectItem>
                        <SelectItem value="warn">{t('actionWarn')}</SelectItem>
                        <SelectItem value="block">{t('actionBlock')}</SelectItem>
                    </SelectContent>
                </Select>
            </div>
        );
    };

    return (
        <div className="flex min-h-0 flex-1 flex-col">
            <MorphingDialogTitle className="shrink-0">
                <header className="mb-4 flex items-center justify-between gap-3">
                    <div className="flex items-center gap-2">
                        <ShieldCheck className="size-5 text-primary" />
                        <h2 className="text-xl font-bold text-card-foreground">{t('dialogTitle')}</h2>
                    </div>
                    <MorphingDialogClose className="relative right-0 top-0" />
                </header>
            </MorphingDialogTitle>

            <div className="min-h-0 flex-1 space-y-5 overflow-y-auto pr-1">
                {/* Base switches */}
                <section className="space-y-3 rounded-2xl border border-border/60 bg-muted/20 p-4">
                    <div className="flex items-center justify-between gap-3">
                        <div>
                            <div className="text-sm font-medium text-foreground">{t('globalEnabled')}</div>
                            <p className="text-xs text-muted-foreground">{t('globalEnabledDesc')}</p>
                        </div>
                        <Switch checked={enabled} onCheckedChange={setEnabled} />
                    </div>
                    <div className="flex items-center justify-between gap-3 border-t border-border/40 pt-3">
                        <div>
                            <div className="text-sm font-medium text-foreground">{t('placeholderNote')}</div>
                            <p className="text-xs text-muted-foreground">{t('placeholderNoteDesc')}</p>
                        </div>
                        <Switch checked={placeholderNote} onCheckedChange={setPlaceholderNote} />
                    </div>
                </section>

                {/* Built-in rules */}
                <section className="space-y-3">
                    <div className="flex items-center justify-between">
                        <div>
                            <h3 className="text-sm font-semibold text-foreground">{t('categorySecrets')}</h3>
                            <p className="text-xs text-muted-foreground">{t('categorySecretsDesc')}</p>
                        </div>
                        <Switch checked={secrets} onCheckedChange={setSecrets} />
                    </div>
                    <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                        {SECRET_KINDS.map((kind) => renderKindRow(kind, secrets))}
                    </div>
                </section>

                <section className="space-y-3">
                    <div className="flex items-center justify-between">
                        <div>
                            <h3 className="text-sm font-semibold text-foreground">{t('categoryPersonal')}</h3>
                            <p className="text-xs text-muted-foreground">{t('categoryPersonalDesc')}</p>
                        </div>
                        <Switch checked={personal} onCheckedChange={setPersonal} />
                    </div>
                    <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                        {PERSONAL_KINDS.map((kind) => renderKindRow(kind, personal))}
                        {OPTIONAL_PERSONAL.map(([category, kind, defaultOn]) => renderKindRow(kind, personal, category, defaultOn))}
                    </div>
                </section>

                {/* Custom words & allowlist */}
                <section className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                    <div className="space-y-2">
                        <label className="text-sm font-semibold text-foreground">{t('customWords')}</label>
                        <textarea
                            className={TEXTAREA_CLASS}
                            value={wordsText}
                            onChange={(e) => setWordsText(e.target.value)}
                            placeholder={t('customWordsPlaceholder')}
                        />
                        <div className="flex flex-wrap items-center gap-4 text-xs text-muted-foreground">
                            <label className="flex items-center gap-1.5">
                                <Switch checked={wordsAnyCase} onCheckedChange={setWordsAnyCase} />
                                {t('wordsAnyCase')}
                            </label>
                            <label className="flex items-center gap-1.5">
                                <Switch checked={wordsWhole} onCheckedChange={setWordsWhole} />
                                {t('wordsWhole')}
                            </label>
                        </div>
                    </div>

                    <div className="space-y-2">
                        <label className="text-sm font-semibold text-foreground">{t('allowlist')}</label>
                        <textarea
                            className={TEXTAREA_CLASS}
                            value={allowText}
                            onChange={(e) => setAllowText(e.target.value)}
                            placeholder={t('allowlistPlaceholder')}
                        />
                        <p className="text-xs text-muted-foreground">{t('allowlistHint')}</p>
                    </div>
                </section>

                {/* Custom regex rules */}
                <section className="space-y-2">
                    <div className="flex items-center justify-between">
                        <div>
                            <h3 className="text-sm font-semibold text-foreground">{t('customRules')}</h3>
                            <p className="text-xs text-muted-foreground">{t('customRulesHint')}</p>
                        </div>
                        <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            className="h-8 rounded-xl text-xs"
                            onClick={() => setRules((prev) => [...prev, { kind: 'CUSTOM', pattern: '' }])}
                        >
                            <Plus className="mr-1 size-3.5" />
                            {t('addRule')}
                        </Button>
                    </div>
                    {rules.length === 0 ? (
                        <p className="rounded-xl border border-dashed border-border/70 px-3 py-2.5 text-xs text-muted-foreground">
                            {t('noCustomRules')}
                        </p>
                    ) : (
                        <div className="space-y-2">
                            {rules.map((rule, idx) => (
                                <div key={idx} className="flex items-center gap-2">
                                    <Input
                                        value={rule.kind}
                                        onChange={(e) =>
                                            setRules((prev) =>
                                                prev.map((item, i) => (i === idx ? { ...item, kind: e.target.value } : item)),
                                            )
                                        }
                                        placeholder={t('ruleKindPlaceholder')}
                                        className="w-36 rounded-xl font-mono text-xs"
                                    />
                                    <Input
                                        value={rule.pattern}
                                        onChange={(e) =>
                                            setRules((prev) =>
                                                prev.map((item, i) => (i === idx ? { ...item, pattern: e.target.value } : item)),
                                            )
                                        }
                                        placeholder={t('rulePatternPlaceholder')}
                                        className="flex-1 rounded-xl font-mono text-xs"
                                    />
                                    <Button
                                        type="button"
                                        variant="ghost"
                                        size="icon"
                                        className="size-8 rounded-xl text-muted-foreground hover:text-destructive"
                                        onClick={() => setRules((prev) => prev.filter((_, i) => i !== idx))}
                                    >
                                        <X className="size-4" />
                                    </Button>
                                </div>
                            ))}
                        </div>
                    )}
                </section>

                {/* Live Try-it Preview */}
                <section className="space-y-2 rounded-2xl border border-border/60 bg-muted/20 p-4">
                    <div className="flex items-center justify-between gap-2">
                        <div>
                            <h3 className="text-sm font-semibold text-foreground">{t('previewTitle')}</h3>
                            <p className="text-xs text-muted-foreground">{t('previewHint')}</p>
                        </div>
                        <Button
                            type="button"
                            size="sm"
                            variant="secondary"
                            className="h-8 rounded-xl text-xs"
                            disabled={redactPreview.isPending || !previewInput.trim()}
                            onClick={handlePreview}
                        >
                            <Play className="mr-1 size-3.5" />
                            {t('previewRun')}
                        </Button>
                    </div>
                    <textarea
                        className={TEXTAREA_CLASS}
                        value={previewInput}
                        onChange={(e) => setPreviewInput(e.target.value)}
                        placeholder={t('previewPlaceholder')}
                    />
                    {previewResult ? (
                        <div className="space-y-2 rounded-xl border border-border bg-background p-3">
                            <div className="flex flex-wrap items-center gap-1.5">
                                {previewResult.blocked ? (
                                    <Badge variant="destructive" className="gap-1 text-xs">
                                        <ShieldAlert className="size-3" />
                                        {t('previewBlocked')}
                                    </Badge>
                                ) : null}
                                {previewResult.hits.length === 0 ? (
                                    <span className="text-xs text-muted-foreground">{t('previewNoHits')}</span>
                                ) : (
                                    previewResult.hits.map((h, i) => (
                                        <Badge key={i} variant="secondary" className="font-mono text-[11px]">
                                            {h.kind} ({h.action}) · {h.len} × {h.count}
                                        </Badge>
                                    ))
                                )}
                            </div>
                            <pre className="max-h-32 overflow-auto whitespace-pre-wrap break-all font-mono text-xs text-foreground">
                                {previewResult.masked}
                            </pre>
                        </div>
                    ) : null}
                </section>
            </div>

            <footer className="mt-4 flex shrink-0 items-center justify-end gap-2 border-t border-border/60 pt-3">
                <Button type="button" variant="outline" className="rounded-xl" onClick={() => setIsOpen(false)} disabled={saving}>
                    {t('cancel')}
                </Button>
                <Button type="button" className="rounded-xl" onClick={handleSave} disabled={saving || !settings}>
                    {saving ? t('saving') : t('save')}
                </Button>
            </footer>
        </div>
    );
}
