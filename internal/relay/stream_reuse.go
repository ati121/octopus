package relay

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	streamTailLimit   = 64 << 10
	streamTailTimeout = 500 * time.Millisecond
)

var streamTailSlots = make(chan struct{}, 64)

// A protocol converter may emit its final event before [DONE] or the last
// HTTP chunk arrives. Keep ownership of that body until the pipeline has
// collected the response and can distinguish a completed turn from an error.
type streamTransport struct {
	base    http.RoundTripper
	pending atomic.Pointer[streamBody]
}

func (t *streamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	parent := req.Context()
	// Forward cancellation (including dial and first-token budgets) until
	// Close. Only a completed stream may outlive the handler's context.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() { cancel(context.Cause(parent)) })
	if parent.Err() != nil {
		cancel(context.Cause(parent))
	}
	res, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		stop()
		cancel(nil)
		return res, err
	}
	body := &streamBody{ReadCloser: res.Body, cancel: cancel, stop: stop}
	mediaType, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	if res.ProtoMajor == 1 && !res.Close && !req.Close && res.StatusCode == http.StatusOK &&
		strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
		body.owner = t
	}
	res.Body = body
	return res, nil
}

type streamBody struct {
	io.ReadCloser
	owner  *streamTransport
	cancel context.CancelCauseFunc
	stop   func() bool
	mu     sync.Mutex
	closed bool
}

func (b *streamBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	n, err := b.ReadCloser.Read(p)
	if err != nil { // EOF already returned the connection, or the read failed.
		b.owner = nil
	}
	return n, err
}

func (b *streamBody) Close() error {
	// A downstream write failure can close the decoder during a blocked
	// Read. Interrupt it before taking the lock; never start a second reader.
	if !b.mu.TryLock() {
		b.cancel(nil)
		b.mu.Lock()
	}
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	if b.stop() && b.owner != nil && b.owner.pending.CompareAndSwap(nil, b) {
		return nil
	}
	defer b.cancel(nil)
	return b.ReadCloser.Close()
}

func (t *streamTransport) finish(completed bool) {
	b := t.pending.Swap(nil)
	if b == nil {
		return
	}
	if !completed {
		b.abort()
		return
	}
	// Never queue work or hold up the response for a slow upstream.
	select {
	case streamTailSlots <- struct{}{}:
		timer := time.AfterFunc(streamTailTimeout, func() { b.cancel(nil) })
		go func() {
			defer func() { <-streamTailSlots }()
			defer timer.Stop()
			defer b.abort()
			_, _ = io.CopyN(io.Discard, b.ReadCloser, streamTailLimit)
		}()
	default:
		b.abort()
	}
}

func (b *streamBody) abort() {
	b.cancel(nil)
	_ = b.ReadCloser.Close()
}
