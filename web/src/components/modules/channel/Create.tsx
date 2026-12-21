import { useState } from 'react';
import {
    MorphingDialogClose,
    MorphingDialogTitle,
    MorphingDialogDescription,
    useMorphingDialog,
} from '@/components/ui/morphing-dialog';
import { useCreateChannel, ChannelType, AutoGroupType } from '@/api/endpoints/channel';
import { useTranslations } from 'next-intl';
import { toast } from '@/components/common/Toast';
import { customProxyURLError } from '@/components/modules/proxy-pool/ProxySelector';
import { ChannelForm, type ChannelFormData } from './Form';

export function CreateDialogContent() {
    const { setIsOpen } = useMorphingDialog();
    const createChannel = useCreateChannel();
    const [formData, setFormData] = useState<ChannelFormData>({
        name: '',
        type: ChannelType.OpenAIChat,
        base_urls: [{ url: '', delay: 0 }],
        custom_header: [],
        ws_mode: 'inherit',
        redact_mode: 'inherit',
        request_zstd: false,
        upstream_keep_alive: false,
        proxy_mode: 'direct',
        proxy_config_id: null,
        proxy_url: '',
        param_override: '',
        endpoint_path: '',
        model_list_path: '',
        keys: [{ enabled: true, channel_key: '', remark: '' }],
        model: '',
        custom_model: '',
        model_types: {},
        auto_sync: false,
        skip_health_probe: false,
        auto_group: AutoGroupType.Inherit,
        enabled: true,
        match_regex: '',
        url_failover: false,
        allow_private_test: false,
    });
    const t = useTranslations('channel.create');
    const tProxy = useTranslations('proxyPool');

    const handleSubmit = (event: React.FormEvent<HTMLFormElement>) => {
        event.preventDefault();
        const normalizedBaseUrls = (formData.base_urls ?? []).filter((u) => u.url.trim()).map((u) => ({
            url: u.url.trim(),
            delay: Number(u.delay || 0),
        }));
        const normalizedKeys = formData.keys
            .filter((k) => k.channel_key.trim())
            .map((k) => ({ enabled: k.enabled, channel_key: k.channel_key, remark: k.remark ?? '' }));
        const normalizedHeaders = (formData.custom_header ?? [])
            .map((h) => ({ header_key: h.header_key.trim(), header_value: h.header_value }))
            .filter((h) => h.header_key && h.header_value !== '');

        const paramOverride = formData.param_override.trim();
        if (formData.proxy_mode === 'pool' && !formData.proxy_config_id) {
            toast.error(tProxy('selectRequired'));
            return;
        }
        const proxyURLError = customProxyURLError(formData);
        if (proxyURLError) {
            toast.error(tProxy(proxyURLError));
            return;
        }
        createChannel.mutate(
            {
                name: formData.name,
                type: formData.type,
                enabled: formData.enabled,
                base_urls: normalizedBaseUrls,
                keys: normalizedKeys,
                model: formData.model,
                custom_model: formData.custom_model,
                model_types: formData.model_types,
                proxy_mode: formData.proxy_mode,
                proxy_config_id: formData.proxy_mode === 'pool' ? formData.proxy_config_id : null,
                proxy_url: formData.proxy_mode === 'custom' ? formData.proxy_url.trim() : '',
                auto_sync: formData.auto_sync,
                skip_health_probe: formData.skip_health_probe,
                auto_group: formData.auto_group,
                custom_header: normalizedHeaders,
                ws_mode: formData.ws_mode,
                redact_mode: formData.redact_mode,
                request_zstd: formData.request_zstd,
                upstream_keep_alive: formData.upstream_keep_alive,
                param_override: paramOverride,
                endpoint_path: formData.endpoint_path.trim(),
                model_list_path: formData.model_list_path.trim(),
                match_regex: formData.match_regex.trim(),
                url_failover: formData.url_failover,
                allow_private_test: formData.allow_private_test,
            },
            {
                onSuccess: () => {
                    setFormData({
                        name: '',
                        type: ChannelType.OpenAIChat,
                        base_urls: [{ url: '', delay: 0 }],
                        custom_header: [],
                        ws_mode: 'inherit',
                        redact_mode: 'inherit',
                        request_zstd: false,
                        upstream_keep_alive: false,
                        proxy_mode: 'direct',
                        proxy_config_id: null,
                        proxy_url: '',
                        param_override: '',
                        endpoint_path: '',
                        model_list_path: '',
                        keys: [{ enabled: true, channel_key: '', remark: '' }],
                        model: '',
                        custom_model: '',
                        model_types: {},
                        auto_sync: false,
                        skip_health_probe: false,
                        auto_group: AutoGroupType.Inherit,
                        enabled: true,
                        match_regex: '',
                        url_failover: false,
                        allow_private_test: false,
                    });
                    setIsOpen(false);
                }
            });
    };

    return (
        <div className="w-screen max-w-full md:max-w-xl h-full min-h-0 flex flex-col">
            <MorphingDialogTitle className="shrink-0">
                <header className="mb-6 flex items-center justify-between">
                    <h2 className="text-2xl font-bold text-card-foreground">{t('dialogTitle')}</h2>
                    <MorphingDialogClose
                        className="relative right-0 top-0"
                        variants={{
                            initial: { opacity: 0, scale: 0.8 },
                            animate: { opacity: 1, scale: 1 },
                            exit: { opacity: 0, scale: 0.8 }
                        }}
                    />
                </header>
            </MorphingDialogTitle>
            <MorphingDialogDescription disableLayoutAnimation className="flex-1 min-h-0 overflow-auto">
                <ChannelForm
                    formData={formData}
                    onFormDataChange={setFormData}
                    onSubmit={handleSubmit}
                    isPending={createChannel.isPending}
                    submitText={t('submit')}
                    pendingText={t('submitting')}
                    idPrefix="new-channel"
                />
            </MorphingDialogDescription>
        </div>
    );
}
