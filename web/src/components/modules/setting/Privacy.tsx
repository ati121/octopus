'use client';

import { useMemo } from 'react';
import { useTranslations } from 'next-intl';
import { ShieldCheck, SlidersHorizontal, FileText } from 'lucide-react';
import { Switch } from '@/components/ui/switch';
import {
    MorphingDialog,
    MorphingDialogContainer,
    MorphingDialogContent,
    MorphingDialogTrigger,
} from '@/components/ui/morphing-dialog';
import { SettingKey, useSettingList, useSetSetting } from '@/api/endpoints/setting';
import { toast } from '@/components/common/Toast';
import { SettingCard, SettingRow } from './shared';
import { PrivacyDialogContent } from './PrivacyDialog';

function countJSONArray(raw: string | undefined): number {
    if (!raw) return 0;
    try {
        const parsed = JSON.parse(raw) as unknown;
        return Array.isArray(parsed) ? parsed.length : 0;
    } catch {
        return 0;
    }
}

export function SettingPrivacy() {
    const t = useTranslations('setting.privacy');
    const tSetting = useTranslations('setting');
    const { data: settings } = useSettingList();
    const setSetting = useSetSetting();

    const state = useMemo(() => {
        const get = (key: string) => settings?.find((s) => s.key === key)?.value;
        return {
            enabled: get(SettingKey.RedactEnabled) === 'true',
            secrets: get(SettingKey.RedactSecrets) !== 'false',
            personal: get(SettingKey.RedactPersonal) === 'true',
            wordsCount: countJSONArray(get(SettingKey.RedactWords)),
            rulesCount: countJSONArray(get(SettingKey.RedactRules)),
            allowCount: countJSONArray(get(SettingKey.RedactAllow)),
        };
    }, [settings]);

    const handleToggleGlobal = (checked: boolean) => {
        setSetting.mutate(
            { key: SettingKey.RedactEnabled, value: checked ? 'true' : 'false' },
            {
                onSuccess: () => toast.success(tSetting('saved')),
                onError: (err) => toast.error(err.message || tSetting('saveFailed')),
            },
        );
    };

    const categoriesSummary = [
        state.secrets ? t('categorySecrets') : null,
        state.personal ? t('categoryPersonal') : null,
    ].filter(Boolean).join(' · ') || t('none');

    const customSummary = t('summaryCustom', {
        words: state.wordsCount,
        rules: state.rulesCount,
        allow: state.allowCount,
    });

    return (
        <SettingCard icon={ShieldCheck} title={t('title')} tooltip={t('cardHint')}>
            <SettingRow icon={ShieldCheck} label={t('globalEnabled')} tooltip={t('globalEnabledHint')}>
                <Switch
                    checked={state.enabled}
                    disabled={setSetting.isPending || !settings}
                    onCheckedChange={handleToggleGlobal}
                />
            </SettingRow>

            <SettingRow icon={SlidersHorizontal} label={t('summaryCategories')}>
                <span className="text-sm text-muted-foreground">{categoriesSummary}</span>
            </SettingRow>

            <SettingRow icon={FileText} label={t('summaryRulesLabel')}>
                <span className="text-sm text-muted-foreground">{customSummary}</span>
            </SettingRow>

            <MorphingDialog>
                <MorphingDialogTrigger className="flex h-10 w-full items-center justify-center rounded-xl bg-secondary text-sm font-medium text-secondary-foreground transition-colors hover:bg-secondary/80">
                    {t('configure')}
                </MorphingDialogTrigger>
                <MorphingDialogContainer>
                    <MorphingDialogContent className="custom-shadow flex max-h-[calc(100vh-2rem)] w-[min(780px,calc(100vw-2rem))] flex-col overflow-hidden rounded-3xl bg-card px-6 py-4 text-card-foreground">
                        <PrivacyDialogContent />
                    </MorphingDialogContent>
                </MorphingDialogContainer>
            </MorphingDialog>
        </SettingCard>
    );
}
