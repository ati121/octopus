package failover

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentFailuresAndStableRecovery(t *testing.T) {
	s := New(3)
	now := time.Now()
	primary := s.Current()
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if next, ok := s.Failed(primary, now); !ok || next.Index != 1 {
				t.Error("concurrent failures skipped the first standby")
			}
		})
	}
	wg.Wait()
	if _, ok := s.Failed(s.Current(), now); !ok || s.Current().Index != 2 {
		t.Fatal("second standby not selected")
	}
	if _, ok := s.Failed(s.Current(), now); ok {
		t.Fatal("exhausted request wrapped around to primary")
	}
	unexpected := func() bool { t.Error("unexpected probe"); return true }
	s.Probe(0, now.Add(59*time.Second), unexpected)
	s.Probe(2, now.Add(time.Hour), unexpected)
	for i, success := range []bool{true, true, false, true, true, true} {
		at := now.Add(time.Duration(i+1) * time.Minute)
		s.Probe(0, at, func() bool { return success })
		s.Probe(0, at, unexpected)
		if i < 3 {
			s.Probe(1, at, func() bool { return true })
		}
		if got, want := s.Current().Index, []int{2, 2, 1, 1, 1, 0}[i]; got != want {
			t.Fatalf("minute %d: active=%d, want=%d", i+1, got, want)
		}
	}
	if _, ok := s.Failed(primary, now.Add(time.Hour)); ok || s.Current().Index != 0 {
		t.Fatal("late error from the old primary epoch caused another switch")
	}
}

func TestRecoveryConnectionOnly(t *testing.T) {
	var calls atomic.Int32
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	plain, secure := httptest.NewServer(handler), httptest.NewTLSServer(handler)
	defer plain.Close()
	defer secure.Close()
	s := New(2)
	client := s.Client(secure.Client(), true)
	if s.Client(secure.Client(), true) != client || client == secure.Client() {
		t.Fatal("expected one reusable, private channel transport")
	}
	if ConnectTimeout != 60*time.Second || client.Transport.(*http.Transport).TLSHandshakeTimeout != ConnectTimeout {
		t.Fatal("wrong connection budget")
	}
	for _, base := range []string{plain.URL, secure.URL} {
		if err := Check(t.Context(), client, base+"/v1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := Check(t.Context(), s.Client(plain.Client(), true), secure.URL); err == nil {
		t.Fatal("recovery accepted invalid certificate")
	}
	if calls.Load() != 0 {
		t.Fatal("recovery sent application data")
	}
}

func TestRecoveryThroughProxy(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodConnect || r.Host != "100.64.0.1:3425" || r.Header.Get("Authorization") != "" || r.URL.Path != "" {
			t.Error("expected a tunnel request without channel credentials or path")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	u, _ := url.Parse(proxy.URL)
	base := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}}
	client := New(2).Client(base, false)
	if err := Check(t.Context(), client, "http://100.64.0.1:3425/v1"); err != nil || calls.Load() != 1 {
		t.Fatalf("tunnel failed: %v calls=%d", err, calls.Load())
	}
}
