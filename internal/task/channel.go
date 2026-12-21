package task

import (
	"context"
	"time"

	"github.com/bestruirui/octopus/internal/failover"
	"github.com/bestruirui/octopus/internal/helper"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/bestruirui/octopus/internal/utils/safe"
)

func ChannelKeepAliveTask() {
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	channels, err := op.ChannelList(ctx)
	if err != nil {
		log.Warnf("cannot list channels for keep-alive: %v", err)
		return
	}
	helper.WarmUpstreams(ctx, channels)
}

var recoverySlots = make(chan struct{}, 8)

func ChannelRecoveryTask() {
	channels, err := op.ChannelList(context.Background())
	if err != nil {
		log.Warnf("cannot list channels for line recovery: %v", err)
		return
	}
	for _, ch := range channels {
		for i := 0; i < ch.ActiveURLIndex; i++ {
			if !ch.Lines.Due(i, time.Now()) {
				continue
			}
			select {
			case recoverySlots <- struct{}{}:
			default:
				return
			}
			safe.Go("channel-line-recovery", func() {
				defer func() { <-recoverySlots }()
				ch.Lines.Probe(i, time.Now(), func() bool {
					ctx, cancel := context.WithTimeout(context.Background(), failover.ConnectTimeout)
					defer cancel()
					client, err := helper.ChannelHTTPClientWithContext(ctx, &ch)
					return err == nil && failover.Check(ctx, client, ch.BaseUrls[i].URL) == nil
				})
			})
		}
	}
}
