import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient } from '../client';
import { logger } from '@/lib/logger';
import { formatStatsMetrics, StatsChannel, type StatsMetricsFormatted } from './stats';
import type { ProxyMode } from './proxy-pool';
import { channelSyncQueries, type ChannelSyncResult } from '@/lib/channel-sync';
/**
 * 渠道类型枚举
 */
export enum ChannelType {
    OpenAIChat = 0,
    OpenAIResponse = 1,
    Anthropic = 2,
    Gemini = 3,
    Volcengine = 4,
    OpenAIEmbedding = 5,
    Codex = 6,
    Rerank = 7,
    SystemOne = 8,
    Decisions = 9,
}

/**
 * 渠道类型对应的协议短名称，与后端 CompactOutboundProtocolName 一致；
 * 站点渠道名后缀、日志里的协议也用这套名称
 */
export const CHANNEL_TYPE_SHORT_LABELS: Record<ChannelType, string> = {
    [ChannelType.OpenAIChat]: 'Chat',
    [ChannelType.OpenAIResponse]: 'Response',
    [ChannelType.Anthropic]: 'Anthropic',
    [ChannelType.Gemini]: 'Gemini',
    [ChannelType.Volcengine]: 'Volcengine',
    [ChannelType.OpenAIEmbedding]: 'Embedding',
    [ChannelType.Codex]: 'Codex',
    [ChannelType.Rerank]: 'Rerank',
    [ChannelType.SystemOne]: 'SystemOne',
    [ChannelType.Decisions]: 'Decisions',
};

/**
 * 自动分组类型枚举
 */
export enum AutoGroupType {
    Inherit = -1, // 跟随全局默认模式
    None = 0,   // 不自动分组
    Fuzzy = 1,  // 模糊匹配
    Exact = 2,  // 准确匹配
    Regex = 3,  // 正则匹配
}

export type ChannelWSMode = 'inherit' | 'off' | 'passthrough' | 'transform';

export type ChannelRedactMode = 'inherit' | 'on' | 'off';

/**
 * 模型级渠道类型：模型名 -> 渠道类型，优先于渠道本身的 type；未设置的模型沿用渠道类型
 */
export type ChannelModelTypes = Record<string, ChannelType>;

export type BaseUrl = {
    url: string;
    delay: number;
};

export type CustomHeader = {
    header_key: string;
    header_value: string;
};

export type ChannelKey = {
    id: number;
    channel_id: number;
    enabled: boolean;
    channel_key: string;
    status_code: number;
    last_use_time_stamp: number;
    remark: string;
};

export type ManagedChannelSource = {
    site_id: number;
    site_account_id: number;
    site_user_group_id?: number | null;
    group_key: string;
};

/**
 * 渠道完整数据（与后端 model.Channel 对齐；数组字段在前端保证为 []）
 */
export type Channel = {
    id: number;
    name: string;
    type: ChannelType;
    enabled: boolean;
    base_urls: BaseUrl[];
    keys: ChannelKey[];
    model: string;
    custom_model: string;
    model_types: ChannelModelTypes;
    proxy_mode: Exclude<ProxyMode, 'inherit'>;
    proxy_config_id?: number | null;
    proxy_url?: string;
    auto_sync: boolean;
    skip_health_probe: boolean;
    auto_group: AutoGroupType;
    custom_header: CustomHeader[];
    ws_mode: ChannelWSMode;
    redact_mode: ChannelRedactMode;
    request_zstd: boolean;
    upstream_keep_alive: boolean;
    param_override?: string | null;
    endpoint_path?: string;
    model_list_path?: string;
    match_regex?: string | null;
    url_failover: boolean;
    allow_private_test: boolean;
    active_url_index: number;
    managed: boolean;
    managed_source?: ManagedChannelSource | null;
    stats: StatsChannel;
};

// Internal type: backend may return null for slice/map fields; normalize in select()
type ChannelServer = Omit<Channel, 'base_urls' | 'custom_header' | 'keys' | 'model_types'> & {
    base_urls: BaseUrl[] | null;
    custom_header: CustomHeader[] | null;
    keys: ChannelKey[] | null;
    model_types: ChannelModelTypes | null;
};

/**
 * 创建渠道请求：必填字段 + 可选字段
 */
export type CreateChannelRequest = {
    name: string;
    type: ChannelType;
    enabled?: boolean;
    base_urls: BaseUrl[];
    keys: Array<Pick<ChannelKey, 'enabled' | 'channel_key' | 'remark'>>;
    model: string;
    custom_model?: string;
    model_types?: ChannelModelTypes;
    proxy_mode?: Exclude<ProxyMode, 'inherit'>;
    proxy_config_id?: number | null;
    proxy_url?: string;
    auto_sync?: boolean;
    skip_health_probe?: boolean;
    auto_group?: AutoGroupType;
    custom_header?: CustomHeader[];
    ws_mode?: ChannelWSMode;
    redact_mode?: ChannelRedactMode;
    request_zstd?: boolean;
    upstream_keep_alive?: boolean;
    param_override?: string | null;
    endpoint_path?: string;
    model_list_path?: string;
    match_regex?: string | null;
    url_failover?: boolean;
    allow_private_test?: boolean;
};

/**
 * 更新渠道请求：id + 可选字段 + keys diff
 */
export type UpdateChannelRequest = {
    id: number;
    name?: string;
    type?: ChannelType;
    enabled?: boolean;
    base_urls?: BaseUrl[];
    model?: string;
    custom_model?: string;
    // 整表替换；传 {} 表示清空所有模型级类型
    model_types?: ChannelModelTypes;
    proxy_mode?: Exclude<ProxyMode, 'inherit'>;
    proxy_config_id?: number | null;
    proxy_url?: string;
    auto_sync?: boolean;
    skip_health_probe?: boolean;
    auto_group?: AutoGroupType;
    custom_header?: CustomHeader[];
    ws_mode?: ChannelWSMode;
    redact_mode?: ChannelRedactMode;
    request_zstd?: boolean;
    upstream_keep_alive?: boolean;
    param_override?: string | null;
    endpoint_path?: string;
    model_list_path?: string;
    match_regex?: string | null;
    url_failover?: boolean;
    allow_private_test?: boolean;
    // keys diff
    keys_to_add?: Array<Pick<ChannelKey, 'enabled' | 'channel_key' | 'remark'>>;
    keys_to_update?: Array<{ id: number; enabled?: boolean; channel_key?: string; remark?: string }>;
    keys_to_delete?: number[];
};

export type FetchModelRequest = {
    type: ChannelType;
    base_urls: BaseUrl[];
    keys: Array<Pick<ChannelKey, 'enabled' | 'channel_key'>>;
    proxy_mode?: Exclude<ProxyMode, 'inherit'>;
    proxy_config_id?: number | null;
    proxy_url?: string;
    model_list_path?: string;
    match_regex?: string | null;
    custom_header?: CustomHeader[];
};

export type ChannelURLTestTarget = Pick<Channel, 'proxy_mode' | 'proxy_config_id' | 'proxy_url' | 'allow_private_test'> & { url: string };

type ChannelURLTestResult =
    | { success: true; duration_ms: number }
    | { success: false; timeout: boolean; reason?: 'private' | 'blocked' };

export function useTestChannelURL() {
    return useMutation({
        mutationFn: (target: ChannelURLTestTarget) =>
            apiClient.post<ChannelURLTestResult>('/api/v1/channel/test-url', target),
        retry: false,
    });
}

/**
 * 获取渠道列表 Hook
 * 
 * @example
 * const { data: channels, isLoading, error } = useChannelList();
 * 
 * if (isLoading) return <Loading />;
 * if (error) return <Error message={error.message} />;
 * 
 * channels?.forEach(channel => console.log(channel.raw.name));
 */
export function useChannelList() {
    return useQuery({
        queryKey: ['channels', 'list'],
        queryFn: async () => {
            return apiClient.get<ChannelServer[]>('/api/v1/channel/list');
        },
        select: (data) => data.map((item) => ({
            raw: ({
                ...item,
                managed: item.managed ?? false,
                managed_source: item.managed_source ?? null,
                base_urls: item.base_urls ?? [],
                url_failover: item.url_failover === true,
                allow_private_test: item.allow_private_test === true,
                active_url_index: item.url_failover ? (item.active_url_index ?? 0) : 0,
                custom_header: item.custom_header ?? [],
                ws_mode: item.ws_mode ?? 'inherit',
                redact_mode: item.redact_mode ?? 'inherit',
                request_zstd: item.request_zstd ?? false,
                upstream_keep_alive: item.upstream_keep_alive === true,
                model_list_path: item.model_list_path ?? '',
                keys: item.keys ?? [],
                model_types: item.model_types ?? {},
                proxy_mode: item.proxy_mode ?? 'direct',
                proxy_config_id: item.proxy_config_id ?? null,
                proxy_url: item.proxy_url ?? '',
                skip_health_probe: item.skip_health_probe ?? false,
            }) satisfies Channel,
            formatted: formatStatsMetrics(item.stats),
        })) as Array<{ raw: Channel; formatted: StatsMetricsFormatted }>,
        refetchInterval: 30000,
    });
}

/**
 * 创建渠道 Hook
 * 
 * @example
 * const createChannel = useCreateChannel();
 * 
 * createChannel.mutate({
 *   name: 'OpenAI',
 *   type: ChannelType.OpenAIChat,
 *   base_urls: [{ url: 'https://api.openai.com', delay: 0 }],
 *   keys: [{ enabled: true, channel_key: 'sk-xxx' }],
 *   model: 'gpt-4',
 * });
 */
export function useCreateChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: CreateChannelRequest) => {
            return apiClient.post<ChannelServer>('/api/v1/channel/create', data);
        },
        onSuccess: (data) => {
            logger.log('渠道创建成功:', data);
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['proxy-pool'] });
            queryClient.invalidateQueries({ queryKey: ['groups', 'list'] });
        },
        onError: (error) => {
            logger.error('渠道创建失败:', error);
        },
    });
}

/**
 * 更新渠道 Hook
 * 
 * @example
 * const updateChannel = useUpdateChannel();
 * 
 * updateChannel.mutate({
 *   id: 1,
 *   name: 'OpenAI Updated',
 *   type: ChannelType.OpenAIChat,
 *   enabled: true,
 *   base_urls: [{ url: 'https://api.openai.com', delay: 0 }],
 *   keys_to_add: [{ enabled: true, channel_key: 'sk-xxx' }],
 *   model: 'gpt-4-turbo',
 *   proxy: false,
 * });
 */
export function useUpdateChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: UpdateChannelRequest) => {
            return apiClient.post<ChannelServer>('/api/v1/channel/update', data);
        },
        onSuccess: (data) => {
            logger.log('渠道更新成功:', data);
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['proxy-pool'] });
            queryClient.invalidateQueries({ queryKey: ['groups', 'list'] });
        },
        onError: (error) => {
            logger.error('渠道更新失败:', error);
        },
    });
}

/**
 * 删除渠道 Hook
 * 
 * @example
 * const deleteChannel = useDeleteChannel();
 * 
 * deleteChannel.mutate(1); // 删除 ID 为 1 的渠道
 */
export function useDeleteChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (id: number) => {
            return apiClient.delete<null>(`/api/v1/channel/delete/${id}`);
        },
        onSuccess: () => {
            logger.log('渠道删除成功');
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['proxy-pool'] });
            queryClient.invalidateQueries({ queryKey: ['groups', 'list'] });
        },
        onError: (error) => {
            logger.error('渠道删除失败:', error);
        },
    });
}

/**
 * 启用/禁用渠道 Hook
 * 
 * @example
 * const enableChannel = useEnableChannel();
 * 
 * enableChannel.mutate({ id: 1, enabled: true }); // 启用 ID 为 1 的渠道
 * enableChannel.mutate({ id: 1, enabled: false }); // 禁用 ID 为 1 的渠道
 */
export function useEnableChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: { id: number; enabled: boolean }) => {
            return apiClient.post<null>('/api/v1/channel/enable', data);
        },
        onSuccess: () => {
            logger.log('渠道状态更新成功');
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['groups', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['groups', 'auto-group', 'config'] });
        },
        onError: (error) => {
            logger.error('渠道状态更新失败:', error);
        },
    });
}

/**
 * 获取渠道模型列表 Hook
 * 
 * @example
 * const fetchModel = useFetchModel();
 * 
 * fetchModel.mutate({
 *   type: ChannelType.OpenAIChat,
 *   base_urls: [{ url: 'https://api.openai.com', delay: 0 }],
 *   keys: [{ enabled: true, channel_key: 'sk-xxx' }],
 *   proxy: false,
 * });
 * 
 * // 在 onSuccess 中获取模型列表
 * fetchModel.data // ['gpt-4', 'gpt-3.5-turbo', ...]
 */
export function useFetchModel() {
    return useMutation({
        mutationFn: async (data: FetchModelRequest) => {
            return apiClient.post<string[]>('/api/v1/channel/fetch-model', data);
        },
        onSuccess: (data) => {
            logger.log('模型列表获取成功:', data);
        },
        onError: (error) => {
            logger.error('模型列表获取失败:', error);
        },
    });
}

/**
 * 获取渠道最后同步时间 Hook
 * 
 * @example
 * const lastSyncTime = useLastSyncTime();
 * 
 * if (lastSyncTime) {
 *   console.log('最后同步时间:', new Date(lastSyncTime).toLocaleString());
 * }
 */
export function useLastSyncTime() {
    return useQuery({
        queryKey: ['channels', 'last-sync-time'],
        queryFn: async () => {
            return apiClient.get<string>('/api/v1/channel/last-sync-time');
        },
        refetchInterval: 30000,
    });
}
/**
 * 同步渠道 Hook
 * 
 * @example
 * const syncChannel = useSyncChannel();
 * 
 * syncChannel.mutate();
 */
export function useSyncChannel() {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: async () => {
            return apiClient.post<ChannelSyncResult | null>('/api/v1/channel/sync');
        },
        // 即使清理分组失败，模型本身也可能已经写入。
        onSettled: () => Promise.all(channelSyncQueries.map((queryKey) =>
            queryClient.invalidateQueries({ queryKey })
        )),
        onError: (error) => {
            logger.error('渠道同步失败:', error);
        },
    });
}
