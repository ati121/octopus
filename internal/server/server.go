package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/conf"
	"github.com/bestruirui/octopus/internal/relay/bodycache"
	_ "github.com/bestruirui/octopus/internal/server/handlers"
	"github.com/bestruirui/octopus/internal/server/middleware"
	"github.com/bestruirui/octopus/internal/server/resp"
	"github.com/bestruirui/octopus/internal/server/router"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/bestruirui/octopus/internal/utils/safe"
	"github.com/bestruirui/octopus/static"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
)

var httpSrv *service

type service struct {
	*http.Server
	cancel  context.CancelFunc
	mu      sync.Mutex
	closing bool
	active  sync.WaitGroup
}

func Start() error {
	addr := net.JoinHostPort(conf.AppConfig.Server.Host, fmt.Sprint(conf.AppConfig.Server.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if conf.IsDebug() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}

	// 启动时清理 Images 请求体临时文件（失败仅告警，不阻断启动）
	tmpDir := bodycache.TmpDirFromEnv()
	olderThan := bodycache.TmpCleanupOlderThanFromEnv()
	if err := bodycache.CleanupOldTmpFiles(tmpDir, bodycache.TmpFilePrefix, olderThan); err != nil {
		log.Warnf("cleanup images tmp files failed: dir=%s prefix=%s olderThan=%s err=%v", tmpDir, bodycache.TmpFilePrefix, olderThan, err)
	}

	r := gin.New()
	r.Use(gin.CustomRecovery(func(c *gin.Context, recovered interface{}) {
		log.Errorf("http panic recovered: %v", recovered)
		resp.Error(c, http.StatusInternalServerError, resp.ErrInternalServer)
		c.Abort()
	}))

	// staticNoGzipExtensions 既是构建期已预压缩(.gz)的文本资源扩展名，也包含
	// 本就不值得压缩的图片格式（gin-contrib/gzip 的默认排除项）。
	// 它们从动态 gzip 排除后由 static 中间件按 Accept-Encoding 返回预压缩变体，
	// 避免 gzipWriter 对预压缩响应二次压缩或误删 Content-Encoding 头。
	staticNoGzipExtensions := []string{
		".js", ".mjs", ".css", ".html", ".svg", ".json", ".txt",
		".xml", ".webmanifest", ".map",
		".png", ".gif", ".jpeg", ".jpg",
	}
	r.Use(gzip.Gzip(gzip.DefaultCompression,
		gzip.WithExcludedPaths([]string{"/v1/"}),
		gzip.WithExcludedPathsRegexs([]string{`/api/v1/log/stream`}),
		gzip.WithExcludedExtensions(staticNoGzipExtensions),
	))

	r.Use(middleware.Logger(middleware.LoggerConfig{
		Enabled:       conf.AppConfig.Log.Access.Enabled || conf.IsDebug(),
		SlowThreshold: time.Duration(conf.AppConfig.Log.Access.SlowThresholdMS) * time.Millisecond,
	}))
	r.Use(middleware.Cors())
	r.Use(middleware.StaticEmbed("/", static.StaticFS))

	if err := router.RegisterAll(r); err != nil {
		ln.Close()
		return err
	}
	httpSrv = newService(r)
	s := httpSrv
	safe.Go("http-listen", func() {
		if err := s.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Errorf("http server listen and serve error: %v", err)
		}
	})
	return nil
}

func Close() error {
	if httpSrv == nil {
		return nil
	}
	return httpSrv.drain(4*time.Second, time.Second)
}

func newService(handler http.Handler) *service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &service{Server: &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}, cancel: cancel}
	// Shutdown does not wait for hijacked WebSocket handlers. Gate admission
	// so no new Add can race Wait, even after a forced connection close.
	s.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		s.active.Add(1)
		s.mu.Unlock()
		defer s.active.Done()
		handler.ServeHTTP(w, r)
	})
	return s
}

func (s *service) drain(grace, cleanup time.Duration) error {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	ctx, stop := context.WithTimeout(context.Background(), grace)
	defer stop()
	err := s.Shutdown(ctx)
	s.cancel()
	if err != nil {
		_ = s.Close()
	}
	done := make(chan struct{})
	go func() { s.active.Wait(); close(done) }()
	select {
	case <-done:
		return err
	case <-time.After(cleanup):
		return fmt.Errorf("HTTP handlers still running after cancellation: %w", context.DeadlineExceeded)
	}
}
