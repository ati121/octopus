import { useTranslations } from 'next-intl';
import { listState } from '@/lib/list-state';

export function ListStatus({ query, count, retry, empty }: {
    query: { isError: boolean; isLoading: boolean };
    count: number;
    retry: () => void;
    empty?: React.ReactNode;
}) {
    const t = useTranslations('listState');
    const state = listState(query, count);
    if (state === 'ready') return null;
    if (state === 'empty' && empty) return empty;
    return (
        <div role="status" className="py-3 text-center text-sm text-muted-foreground">
            {t(state)}
            {state === 'failed' && (
                <button type="button" className="ml-2 text-primary underline" onClick={() => retry()}>{t('retry')}</button>
            )}
        </div>
    );
}
