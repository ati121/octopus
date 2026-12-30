package cmd

import (
	"context"
	"errors"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/bestruirui/octopus/internal/utils/shutdown"
	"testing"
	"time"
)

func TestDrainBeforeFinalSave(t *testing.T) {
	shutdown.Init(log.Logger)
	scheduled, startup, request := make(chan struct{}), make(chan struct{}), make(chan struct{})
	started, saved, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	shutdown.Register(func() error {
		select {
		case <-saved:
		default:
			t.Error("closed before save")
		}
		close(closed)
		return nil
	})
	shutdown.Register(func() error { close(saved); return nil })
	shutdown.Register(func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		return drainWork(ctx, scheduled, startup, func() error { close(started); <-request; return nil })
	})
	go shutdown.Shutdown()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("HTTP drain not started concurrently")
	}
	close(request)
	close(startup)
	select {
	case <-saved:
		t.Fatal("saved before scheduled task completed")
	case <-time.After(40 * time.Millisecond):
	}
	close(scheduled)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("missing final close")
	}
	shutdown.Shutdown()
}

func TestDrainSharedDeadline(t *testing.T) {
	for _, timeout := range []time.Duration{0, 50 * time.Millisecond} {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		blocked := make(chan struct{})
		err := drainWork(ctx, blocked, blocked, func() error { <-blocked; return nil })
		close(blocked)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
}
