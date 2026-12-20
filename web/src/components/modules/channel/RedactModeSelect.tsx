'use client';

import { useId } from 'react';
import { useTranslations } from 'next-intl';
import type { ChannelRedactMode } from '@/api/endpoints/channel';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';

export function RedactModeSelect({ value, onChange }: {
    value: ChannelRedactMode;
    onChange: (value: ChannelRedactMode) => void;
}) {
    const t = useTranslations('channel.form');
    const id = useId();
    return (
        <div className="space-y-2 rounded-xl border bg-card p-4">
            <label htmlFor={id} className="text-sm font-medium text-card-foreground">{t('redactMode')}</label>
            <Select value={value} onValueChange={(v) => onChange(v as ChannelRedactMode)}>
                <SelectTrigger id={id} className="w-full rounded-xl">
                    <SelectValue />
                </SelectTrigger>
                <SelectContent className="rounded-xl">
                    <SelectItem value="inherit">{t('redactModeInherit')}</SelectItem>
                    <SelectItem value="on">{t('redactModeOn')}</SelectItem>
                    <SelectItem value="off">{t('redactModeOff')}</SelectItem>
                </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">{t('redactModeHint')}</p>
        </div>
    );
}
