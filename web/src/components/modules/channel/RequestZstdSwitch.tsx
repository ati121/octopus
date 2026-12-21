'use client';

import { useId } from 'react';
import { useTranslations } from 'next-intl';
import { Switch } from '@/components/ui/switch';

export function RequestZstdSwitch({ checked, onChange }: {
    checked: boolean;
    onChange: (checked: boolean) => void;
}) {
    const t = useTranslations('channel.form');
    const id = useId();
    return (
        <div className="flex items-start justify-between gap-4 rounded-xl border bg-card p-4">
            <div className="space-y-1">
                <label htmlFor={id} className="cursor-pointer text-sm font-medium text-card-foreground">
                    {t('requestZstd')}
                </label>
                <p id={`${id}-hint`} className="text-xs text-muted-foreground">{t('requestZstdHint')}</p>
            </div>
            <Switch id={id} aria-describedby={`${id}-hint`} checked={checked} onCheckedChange={onChange} className="mt-1" />
        </div>
    );
}
