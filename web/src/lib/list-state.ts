export function listState(query: { isError: boolean; isLoading: boolean }, count: number) {
    if (query.isError) return 'failed';
    if (count) return 'ready';
    return query.isLoading ? 'loading' : 'empty';
}
