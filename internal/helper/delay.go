package helper

import (
	"context"
	"errors"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
)

func GetUrlDelay(httpClient *http.Client, url string, ctx context.Context) (int, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return 0, err
	}
	// 防止 Go 默认 User-Agent 泄露到上游
	req.Header.Set("User-Agent", "")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return int(time.Since(start).Milliseconds()), nil
}

const channelURLTestTimeout = 60 * time.Second

// TestChannelURL measures one fresh HEAD exchange without changing the shared
// connection pool, channel delays, or route selection. Any HTTP response counts.
func TestChannelURL(ctx context.Context, channel *model.Channel, target string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, channelURLTestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil || req.URL.Hostname() == "" || req.URL.User != nil || req.URL.Fragment != "" ||
		(req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return 0, errors.New("invalid channel URL")
	}
	client, err := ChannelHTTPClientWithContext(ctx, channel)
	if err != nil {
		return 0, err
	}
	base, ok := client.Transport.(*http.Transport)
	if !ok {
		return 0, errors.New("unsupported channel transport")
	}
	transport := base.Clone()
	defer transport.CloseIdleConnections()
	// Clone retains the relay's TLS session cache. Keep probes independent.
	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig.ClientSessionCache = nil
	}
	transport.TLSHandshakeTimeout = channelURLTestTimeout
	dialer := &net.Dialer{Timeout: channelURLTestTimeout}
	if channel.ProxyMode == model.ProxyUsageModeDirect || channel.ProxyMode == "" {
		// Check the actual dial address after DNS, without resolving the host twice.
		dialer.ControlContext = func(ctx context.Context, _, addr string, _ syscall.RawConn) error {
			ip, _, err := net.SplitHostPort(addr)
			if err != nil {
				return err
			}
			return op.ValidateTestTargetHost(ctx, ip)
		}
		transport.DialContext = dialer.DialContext
	} else if err := op.ValidateTestTargetHost(ctx, req.URL.Hostname()); err != nil {
		return 0, err
	} else if transport.Proxy != nil {
		// HTTP(S) proxies use a standard dialer. SOCKS needs its own DialContext.
		transport.DialContext = dialer.DialContext
	}
	req.Header.Set("User-Agent", "")
	start := time.Now()
	// RoundTrip does not follow redirects or add cookies or credentials.
	res, err := transport.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	return time.Since(start).Milliseconds(), nil
}
