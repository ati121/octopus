package helper

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bestruirui/octopus/internal/model"
)

const upstreamIdleInterval = 45 * time.Second

// The cached client identifies the proxy/transport. Projected channels sharing
// an origin and client need only one probe, regardless of their paths or keys.
type upstreamTarget struct {
	client *http.Client
	origin string
}

func upstreamOrigin(base string) string {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	// Never copy userinfo, signed paths, query parameters or endpoint overrides.
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	return (&url.URL{Scheme: u.Scheme, Host: host, Path: "/"}).String()
}

type upstreamActivity struct {
	active   int
	next     time.Time
	failures int
}

var upstreamPool = struct {
	sync.Mutex
	hasTargets atomic.Bool
	entries    map[upstreamTarget]*upstreamActivity
}{entries: make(map[upstreamTarget]*upstreamActivity)}

// TrackUpstream postpones probes while a relay is running, including long SSE
// responses. A real request never waits for a probe to finish.
func TrackUpstream(client *http.Client, base string, enabled bool) func() {
	// Traffic on a sibling channel can keep the very same connection busy.
	// Avoid URL parsing on the default path when no targets are configured.
	if !enabled && !upstreamPool.hasTargets.Load() {
		return func() {}
	}
	key := upstreamTarget{client, upstreamOrigin(base)}
	upstreamPool.Lock()
	state := upstreamPool.entries[key]
	if state == nil {
		if !enabled {
			upstreamPool.Unlock()
			return func() {}
		}
		state = &upstreamActivity{}
		upstreamPool.entries[key] = state
	}
	state.active++
	upstreamPool.Unlock()
	return func() {
		upstreamPool.Lock()
		state.active--
		state.next = time.Now().Add(upstreamIdleInterval)
		state.failures = 0
		upstreamPool.Unlock()
	}
}

// WarmUpstreams runs on the non-overlapping task scheduler. Rebuild the set
// from the current channel cache so disabled/deleted routes stop being polled.
func WarmUpstreams(ctx context.Context, channels []model.Channel) {
	targets := make(map[upstreamTarget]bool)
	for i := range channels {
		if ctx.Err() != nil {
			return
		}
		ch := &channels[i]
		if !ch.Enabled || !ch.UpstreamKeepAlive {
			continue
		}
		origin := upstreamOrigin(ch.GetBaseUrl())
		if origin == "" {
			continue
		}
		client, err := ChannelHTTPClientWithContext(ctx, ch)
		if err == nil {
			targets[upstreamTarget{client, origin}] = true
		}
	}
	upstreamPool.Lock()
	upstreamPool.hasTargets.Store(len(targets) != 0)
	for key := range upstreamPool.entries {
		if !targets[key] {
			delete(upstreamPool.entries, key)
		}
	}
	for key := range targets {
		if upstreamPool.entries[key] == nil {
			upstreamPool.entries[key] = &upstreamActivity{}
		}
	}
	upstreamPool.Unlock()

	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, 6)
	for key := range targets {
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-slots }()
			key.warm(ctx, time.Now())
		})
	}
}

func (key upstreamTarget) warm(ctx context.Context, now time.Time) {
	upstreamPool.Lock()
	state := upstreamPool.entries[key]
	if state == nil || state.active != 0 || now.Before(state.next) || ctx.Err() != nil {
		upstreamPool.Unlock()
		return
	}
	next := now.Add(upstreamIdleInterval)
	state.next = next
	upstreamPool.Unlock()

	ok := key.probe(ctx)
	upstreamPool.Lock()
	defer upstreamPool.Unlock()
	if state.active != 0 || !state.next.Equal(next) {
		return // Real traffic superseded this probe.
	}
	if ok {
		state.failures = 0
	} else {
		state.failures = min(state.failures+1, 4)
		state.next = now.Add(min(upstreamIdleInterval<<state.failures, 10*time.Minute))
	}
}

func (key upstreamTarget) probe(parent context.Context) bool {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, key.origin, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "")
	// Use only the shared transport. No cookie jar, redirects, authentication,
	// model requests, relay statistics or circuit-breaker events.
	res, err := key.client.Transport.RoundTrip(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	// A gateway can require authentication or have no route at / and still
	// leave a perfectly reusable connection. Back off on overload and errors.
	return !res.Close && res.StatusCode < 500 && res.StatusCode != http.StatusTooManyRequests && res.StatusCode != http.StatusRequestTimeout
}
