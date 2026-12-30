package shutdown

import (
	"sync"
	"testing"

	"github.com/bestruirui/octopus/internal/utils/log"
)

func TestConcurrentShutdown(t *testing.T) {
	Init(log.Logger)
	var order string
	for _, stage := range []string{"db", "save", "drain"} {
		Register(func() error { order += stage; return nil })
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); Shutdown() }()
	}
	wg.Wait()
	if order != "drainsavedb" {
		t.Fatalf("shutdown order: %s", order)
	}
}
