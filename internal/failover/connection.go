package failover

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
)

// Client keeps a reusable transport for both relay traffic and keep-alive.
// The ordinary transport has shorter TCP/TLS limits. Do not mutate it, or
// replace the custom DialContext used by SOCKS proxies.
func (s *State) Client(base *http.Client, direct bool) *http.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base == base {
		return s.client
	}
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
	tr := base.Transport.(*http.Transport).Clone()
	if direct || tr.Proxy != nil {
		tr.DialContext = (&net.Dialer{Timeout: ConnectTimeout}).DialContext
	} else {
		// The SOCKS dialer can report a tunnel failure after its own TCP
		// connection succeeded. Bound detached dials and surface that failure.
		dial := tr.DialContext
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, ConnectTimeout)
			defer cancel()
			conn, err := dial(ctx, network, addr)
			if trace := httptrace.ContextClientTrace(ctx); err != nil && trace != nil && trace.ConnectDone != nil {
				trace.ConnectDone(network, addr, err)
			}
			return conn, err
		}
	}
	tr.TLSHandshakeTimeout = ConnectTimeout
	c := *base
	c.Transport = tr
	s.base, s.client = base, &c
	return &c
}

func address(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	port := "80"
	if u.Scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// Check uses a fresh connection and the same proxy as the channel. It sends
// no HTTP request, path, key or model payload to the upstream service.
func Check(ctx context.Context, client *http.Client, base string) error {
	ctx, cancel := context.WithTimeout(ctx, ConnectTimeout)
	defer cancel()
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(base), "##"))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("invalid recovery URL")
	}
	tr := client.Transport.(*http.Transport)
	var proxy *url.URL
	if tr.Proxy != nil {
		proxy, err = tr.Proxy(&http.Request{URL: u})
		if err != nil {
			return err
		}
	}
	peer := u
	if proxy != nil {
		peer = proxy
	}
	raw, err := tr.DialContext(ctx, "tcp", address(peer))
	if err != nil {
		return err
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	conn := raw
	handshake := func(target *url.URL) error {
		if target.Scheme != "https" {
			return nil
		}
		cfg := &tls.Config{ServerName: target.Hostname()}
		if tr.TLSClientConfig != nil {
			cfg.RootCAs = tr.TLSClientConfig.RootCAs
		}
		secured := tls.Client(conn, cfg)
		if err := secured.HandshakeContext(ctx); err != nil {
			return err
		}
		conn = secured
		return nil
	}
	if proxy != nil {
		if err := handshake(proxy); err != nil {
			return err
		}
		// A TCP connection to the proxy alone says nothing about the node.
		tunnel := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: address(u)}, Host: address(u), Header: make(http.Header)}
		if proxy.User != nil {
			password, _ := proxy.User.Password()
			token := base64.StdEncoding.EncodeToString([]byte(proxy.User.Username() + ":" + password))
			tunnel.Header.Set("Proxy-Authorization", "Basic "+token)
		}
		if err := tunnel.Write(conn); err != nil {
			return err
		}
		res, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, 1<<20)), tunnel)
		if err != nil || res.StatusCode != http.StatusOK {
			return errors.New("recovery tunnel unavailable")
		}
	}
	return handshake(u)
}
