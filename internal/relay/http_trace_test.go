package relay

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/relay/balancer"
)

func TestHTTPTraceHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	tr := server.Client().Transport.(*http.Transport)
	tr.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(2)
	for _, tc := range []struct{ reuse, resume bool }{{false, false}, {true, false}, {false, true}} {
		if tc.resume {
			tr.CloseIdleConnections()
		}
		iter := balancer.NewIterator(model.Group{Mode: model.GroupModeFailover, Items: []model.GroupItem{{ChannelID: 1}}}, 0, "trace")
		if !iter.Next() {
			t.Fatal("missing candidate")
		}
		span := iter.StartAttempt(1, 1, "fixture", time.Now().Add(-time.Second))
		client := &http.Client{Transport: tracedTransport{base: tr, span: span}}
		res, err := client.Post(server.URL, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		span.End(model.AttemptSuccess, res.StatusCode, "")
		info := iter.Attempts()[0].HTTP
		if info == nil || info.Protocol != "HTTP/2.0" || info.Reused == nil || *info.Reused != tc.reuse || info.TLSResumed != tc.resume {
			t.Fatalf("unexpected connection state for %+v: %+v", tc, info)
		}
		if (info.TCPMs == nil) != tc.reuse || (info.TLSMs == nil) != tc.reuse || info.AcquireMs == nil || info.WriteMs == nil || info.RelayToWriteMs == nil || *info.RelayToWriteMs < 1000 || info.RequestBytes != 2 {
			t.Fatalf("unexpected timing or request size for %+v: %+v", tc, info)
		}
	}
}

func TestHTTPTraceStaleConnectionRetry(t *testing.T) {
	timings := httpTimings{start: time.Now()}
	hooks := timings.hooks()
	hooks.GotConn(httptrace.GotConnInfo{Reused: true, IdleTime: time.Minute})
	hooks.WroteRequest(httptrace.WroteRequestInfo{})
	hooks.GetConn("fixture")
	hooks.DNSStart(httptrace.DNSStartInfo{})
	hooks.DNSDone(httptrace.DNSDoneInfo{})
	hooks.ConnectStart("tcp", "fixture")
	hooks.ConnectDone("tcp", "fixture", io.EOF)
	info, wrote := timings.snapshot()
	if !wrote.IsZero() || info.Reused != nil || info.IdleMs != 0 || info.WriteMs != nil || info.WaitMs != nil || info.DNSMs == nil || info.TCPMs == nil {
		t.Fatalf("reported stale connection or missing failed dial: %+v", info)
	}
}
