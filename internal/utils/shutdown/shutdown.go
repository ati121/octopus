package shutdown

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

type logger interface {
	Infof(template string, args ...interface{})
	Errorf(template string, args ...interface{})
	Warnf(template string, args ...interface{})
	Debugf(template string, args ...interface{})
}

var ilog logger
var funcs []func() error
var once sync.Once

func Init(log logger) {
	ilog = log
	once = sync.Once{}
	funcs = make([]func() error, 0)
}

func Register(fn func() error) {
	funcs = append(funcs, fn)
}

func Listen() {
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	ilog.Infof("Program started, press Ctrl+C to exit")
	sig := <-quit
	signal.Stop(quit)
	ilog.Warnf("Received exit signal: %v", sig)
	Shutdown()
}

func Shutdown() {
	once.Do(func() {
		// Keep signal and in-process update paths within Docker's 10s grace.
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := len(funcs) - 1; i >= 0; i-- {
				if err := funcs[i](); err != nil {
					ilog.Errorf("Closing functions execution failed: %v", err)
				}
			}
		}()
		select {
		case <-done:
			ilog.Infof("Shutdown completed")
		case <-time.After(9 * time.Second):
			ilog.Warnf("Shutdown timed out; some data may not have been saved")
		}
	})
}
