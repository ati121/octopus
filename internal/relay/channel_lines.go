package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/failover"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/utils/log"
)

var (
	errLineTimeout   = errors.New("channel connection timeout")
	errWSDialTimeout = errors.New("websocket dial deadline reached")
	errSubmitted     = errors.New("upstream delivery uncertain; refusing to replay")
)

type channelLineIndexKey struct{}

// Build a fresh protocol request for each base, including its own path and TLS
// name. Only an actual failure before acquiring a connection permits this.
func withChannelLines(ctx context.Context, ch *model.Channel, call func(context.Context, string) (int, error)) (int, error) {
	if ch.Lines == nil {
		return call(ctx, ch.GetBaseUrl())
	}
	line := ch.Lines.Current()
	for {
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
		base := strings.TrimSpace(ch.BaseUrls[line.Index].URL)
		// Snapshot the selected line before dialing. Another request or a recovery
		// probe may change the channel's current line before this request finishes.
		lineCtx := context.WithValue(ctx, channelLineIndexKey{}, line.Index)
		status, err, failed := tryLine(lineCtx, base, failover.ConnectTimeout, call)
		if !failed || ctx.Err() != nil {
			return status, err
		}
		next, ok := ch.Lines.Failed(line, time.Now())
		if !ok {
			return status, err
		}
		log.Warnf("channel %d: connection failed on line %d, trying line %d", ch.ID, line.Index, next.Index)
		line = next
	}
}

// The timer covers one acquisition (DNS, TCP, proxy and TLS together). Trace
// hooks may race a cancelled dial or a competing IPv4/IPv6 connection. Once
// GotConn fires we conservatively assume the upstream may have received data.
func tryLine(parent context.Context, base string, timeout time.Duration, call func(context.Context, string) (int, error)) (int, error, bool) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var mu sync.Mutex
	var timer *time.Timer
	var connected, dialError, response, done bool
	record := func(err error) {
		if err != nil {
			mu.Lock()
			dialError = true
			mu.Unlock()
		}
	}
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			mu.Lock()
			defer mu.Unlock()
			if timer == nil && !done {
				timer = time.AfterFunc(timeout, func() {
					mu.Lock()
					defer mu.Unlock()
					if !connected && !done {
						cancel(errLineTimeout)
					}
				})
			}
		},
		DNSDone:          func(info httptrace.DNSDoneInfo) { record(info.Err) },
		ConnectDone:      func(_, _ string, err error) { record(err) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) { record(err) },
		GotConn: func(httptrace.GotConnInfo) {
			mu.Lock()
			connected = true
			if timer != nil {
				timer.Stop()
			}
			mu.Unlock()
		},
		GotFirstResponseByte: func() {
			mu.Lock()
			response = true
			mu.Unlock()
		},
	}
	ctx = httptrace.WithClientTrace(ctx, trace)
	status, err := call(ctx, base)
	mu.Lock()
	// AxonHub limits one WebSocket handshake to 30s. If it expired before
	// acquiring a socket, use the remainder of this same line's 60s budget.
	if timer != nil && !connected && !response && ctx.Err() == nil && errors.Is(err, errWSDialTimeout) {
		mu.Unlock()
		status, err = call(ctx, base)
		mu.Lock()
	}
	defer mu.Unlock()
	done = true
	if timer != nil {
		timer.Stop()
	}
	if err == nil || parent.Err() != nil || errors.Is(err, errSubmitted) {
		return status, err, false
	}
	if connected || response {
		if !response || status < http.StatusBadRequest {
			err = fmt.Errorf("%w: %w", errSubmitted, err)
		}
		return status, err, false
	}
	if errors.Is(context.Cause(ctx), errLineTimeout) || errors.Is(err, errWSDialTimeout) {
		return 0, errLineTimeout, true
	}
	return status, err, timer != nil && dialError
}

// In failover mode, starting the response budget on GotConn keeps a short
// first-token timeout from expiring during DNS or a standby connection.
func responseBudget(ctx context.Context, duration time.Duration, cause error, websocket bool) *firstTokenBudget {
	ctx, cancel := context.WithCancelCause(ctx)
	b := &firstTokenBudget{cancel: cancel}
	start := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.stopped && b.timer == nil {
			var timer *time.Timer
			timer = time.AfterFunc(duration, func() {
				b.mu.Lock()
				defer b.mu.Unlock()
				if !b.stopped && timer == b.timer {
					cancel(cause)
				}
			})
			b.timer = timer
		}
	}
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { start() }}
	if websocket {
		// Pooled WS turns have no HTTP trace. Pause only for a fresh dial.
		start()
		trace.GetConn = func(string) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.timer != nil {
				b.timer.Stop()
				b.timer = nil
			}
		}
	}
	b.ctx = httptrace.WithClientTrace(ctx, trace)
	return b
}

func (ra *relayAttempt) upstreamBudget(ctx context.Context, websocket bool) context.Context {
	if ra.channel.Lines == nil {
		budget := ra.attachFirstTokenBudget((&http.Request{}).WithContext(ctx))
		return ra.attachRequestTimeout(budget).Context()
	}
	ra.firstTokenBudget = nil
	if ra.shouldUseFirstTokenBudget() {
		ra.firstTokenBudget = responseBudget(ctx, time.Duration(ra.firstTokenTimeOutSec)*time.Second, errFirstTokenTimeout, websocket)
	} else if ra.internalRequest.Stream == nil || !*ra.internalRequest.Stream {
		ra.firstTokenBudget = responseBudget(ctx, time.Duration(relayRequestTimeoutSeconds())*time.Second, errRequestTimeout, websocket)
	}
	if ra.firstTokenBudget != nil {
		return ra.firstTokenBudget.ctx
	}
	return ctx
}
