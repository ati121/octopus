package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestDrain(t *testing.T) {
	for _, mode := range []string{"normal", "timeout", "hijacked"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			entered, finished, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			s := newService(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finished)
				if mode == "hijacked" {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
				}
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					if mode == "normal" {
						t.Error("request canceled before graceful completion")
					}
				case <-time.After(3 * time.Second):
					t.Error("request never canceled")
				}
			}))
			go s.Serve(ln)
			defer s.Close()
			conn, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("request not admitted")
			}
			if mode == "normal" {
				time.AfterFunc(50*time.Millisecond, func() { close(release) })
			}
			err = s.drain(500*time.Millisecond, time.Second)
			if mode == "timeout" {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			select {
			case <-finished:
			default:
				t.Fatal("drain returned before handler finished")
			}
		})
	}
}
