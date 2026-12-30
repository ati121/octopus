package helper

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/bestruirui/octopus/internal/client"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
)

func ChannelHttpClient(channel *model.Channel) (*http.Client, error) {
	return ChannelHTTPClientWithContext(context.Background(), channel)
}

func ChannelHTTPClientWithContext(ctx context.Context, channel *model.Channel) (*http.Client, error) {
	base, err := channelClient(ctx, channel)
	if err != nil || channel.Lines == nil {
		return base, err
	}
	return channel.Lines.Client(base, channel.ProxyMode == "" || channel.ProxyMode == model.ProxyUsageModeDirect), nil
}

func channelClient(ctx context.Context, channel *model.Channel) (*http.Client, error) {
	if channel == nil {
		return nil, errors.New("channel is nil")
	}
	switch channel.ProxyMode {
	case "", model.ProxyUsageModeDirect:
		return client.GetHTTPClientSystemProxy(false)
	case model.ProxyUsageModeSystem:
		return client.GetHTTPClientSystemProxy(true)
	case model.ProxyUsageModePool:
		if channel.ProxyConfigID == nil || *channel.ProxyConfigID <= 0 {
			return nil, fmt.Errorf("proxy config id is required when proxy mode is pool")
		}
		proxyURL, err := op.ProxyURLForConfig(*channel.ProxyConfigID, ctx)
		if err != nil {
			return nil, err
		}
		return client.GetHTTPClientCustomProxy(proxyURL)
	case model.ProxyUsageModeCustom:
		return client.GetHTTPClientCustomProxy(channel.ProxyURL)
	default:
		return nil, fmt.Errorf("unsupported proxy mode: %s", channel.ProxyMode)
	}
}

func ChannelAutoGroup(channel *model.Channel, ctx context.Context) error {
	return op.ChannelAutoGroup(channel, ctx)
}
