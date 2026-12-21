package client

import (
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUpstreamTLSResumption(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	c, err := newHTTPClientNoProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseIdleConnections()
	tr := c.Transport.(*http.Transport)
	if tr.IdleConnTimeout != 10*time.Minute || tr.MaxIdleConnsPerHost != 100 || tr.TLSClientConfig.ClientSessionCache == nil || tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("unexpected HTTP connection pool or TLS configuration")
	}
	tr.TLSClientConfig.RootCAs = x509.NewCertPool()
	tr.TLSClientConfig.RootCAs.AddCert(s.Certificate())
	for _, resumed := range []bool{false, true} {
		res, err := c.Get(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err != nil || res.ProtoMajor != 2 || res.TLS.DidResume != resumed {
			t.Fatalf("protocol %s, resumed %v, want %v: %v", res.Proto, res.TLS.DidResume, resumed, err)
		}
		c.CloseIdleConnections()
	}
}

func TestCustomProxyClientIsReused(t *testing.T) {
	const proxyURL = "http://127.0.0.1:18080"
	clientLock.Lock()
	delete(customProxyClients, proxyURL)
	clientLock.Unlock()
	t.Cleanup(func() {
		clientLock.Lock()
		if entry := customProxyClients[proxyURL]; entry != nil && entry.client != nil {
			entry.client.CloseIdleConnections()
		}
		delete(customProxyClients, proxyURL)
		clientLock.Unlock()
	})

	first, err := GetHTTPClientCustomProxy(proxyURL)
	if err != nil {
		t.Fatalf("first client: %v", err)
	}
	second, err := GetHTTPClientCustomProxy(proxyURL)
	if err != nil {
		t.Fatalf("second client: %v", err)
	}
	if first != second {
		t.Fatal("expected custom proxy client to be reused")
	}
}
