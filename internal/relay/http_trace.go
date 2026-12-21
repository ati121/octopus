package relay

import (
	"crypto/tls"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/relay/balancer"
)

// The net/http hooks can run concurrently and even after RoundTrip returns
// (e.g. a losing dial). Copy only completed phases into the attempt log.
type httpTimings struct {
	mu                       sync.Mutex
	start, got, wrote, first time.Time
	dns, tcp, tls            time.Time
	info                     model.UpstreamHTTP
}

func phaseMs(start, end time.Time) *int64 {
	if start.IsZero() || end.Before(start) {
		return nil
	}
	return new(end.Sub(start).Milliseconds())
}

func (t *httpTimings) hooks() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn: func(_ string) {
			t.mu.Lock()
			// net/http can discard a stale pooled connection and retry. Keep
			// the total acquisition time but report only the final connection.
			if !t.got.IsZero() {
				t.info = model.UpstreamHTTP{}
				t.got, t.wrote, t.first = time.Time{}, time.Time{}, time.Time{}
				t.dns, t.tcp, t.tls = time.Time{}, time.Time{}, time.Time{}
			}
			t.mu.Unlock()
		},
		DNSStart: func(httptrace.DNSStartInfo) {
			t.mu.Lock()
			t.dns = time.Now()
			t.mu.Unlock()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			t.mu.Lock()
			t.info.DNSMs = phaseMs(t.dns, time.Now())
			t.mu.Unlock()
		},
		ConnectStart: func(_, _ string) {
			t.mu.Lock()
			if t.tcp.IsZero() {
				t.tcp = time.Now()
			}
			t.mu.Unlock()
		},
		ConnectDone: func(_, _ string, err error) {
			t.mu.Lock()
			// A dual-stack dial may race several addresses. Measure the wall
			// time to the successful connection, never the sum of all dials.
			if t.got.IsZero() && (err == nil || t.info.TCPMs == nil) {
				t.info.TCPMs = phaseMs(t.tcp, time.Now())
			}
			t.mu.Unlock()
		},
		TLSHandshakeStart: func() {
			t.mu.Lock()
			t.tls = time.Now()
			t.mu.Unlock()
		},
		TLSHandshakeDone: func(state tls.ConnectionState, _ error) {
			t.mu.Lock()
			t.info.TLSMs = phaseMs(t.tls, time.Now())
			t.info.TLSResumed = state.DidResume
			t.mu.Unlock()
		},
		GotConn: func(conn httptrace.GotConnInfo) {
			t.mu.Lock()
			t.got = time.Now()
			t.wrote, t.first = time.Time{}, time.Time{}
			t.info.Reused = new(conn.Reused)
			t.info.IdleMs = conn.IdleTime.Milliseconds()
			t.mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				t.mu.Lock()
				t.wrote = time.Now()
				t.mu.Unlock()
			}
		},
		GotFirstResponseByte: func() {
			t.mu.Lock()
			t.first = time.Now()
			t.mu.Unlock()
		},
	}
}

func (t *httpTimings) snapshot() (model.UpstreamHTTP, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	info := t.info
	if info.Reused != nil && *info.Reused {
		// Ignore callbacks from a speculative dial when a pooled connection won.
		info.DNSMs, info.TCPMs, info.TLSMs, info.TLSResumed = nil, nil, nil, false
	}
	info.AcquireMs = phaseMs(t.start, t.got)
	info.WriteMs = phaseMs(t.got, t.wrote)
	info.WaitMs = phaseMs(t.wrote, t.first)
	return info, t.wrote
}

type tracedTransport struct {
	base http.RoundTripper
	span *balancer.AttemptSpan
}

func (t tracedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.span == nil {
		return t.base.RoundTrip(req)
	}
	times := &httpTimings{start: time.Now()}
	ctx := httptrace.WithClientTrace(req.Context(), times.hooks())
	res, err := t.base.RoundTrip(req.WithContext(ctx))
	info, wrote := times.snapshot()
	if index, ok := ctx.Value(channelLineIndexKey{}).(int); ok {
		info.LineIndex = &index
	}
	if res != nil {
		info.Protocol = res.Proto
	}
	if req.ContentLength > 0 {
		info.RequestBytes = req.ContentLength
		if req.Header.Get("Content-Encoding") == "zstd" {
			info.ZstdOriginalBytes, _ = ctx.Value(zstdOriginalSize{}).(int64)
		}
	}
	t.span.SetHTTP(&info, wrote)
	return res, err
}
