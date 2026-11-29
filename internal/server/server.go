package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/api"
	"github.com/looplj/axonhub/internal/server/backup"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/dependencies"
	"github.com/looplj/axonhub/internal/server/events"
	"github.com/looplj/axonhub/internal/server/gc"
	"github.com/looplj/axonhub/internal/server/gql"
	"github.com/looplj/axonhub/internal/server/gql/openapi"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/internal/server/plugin"
	"github.com/looplj/axonhub/internal/server/realtime"
	"github.com/looplj/axonhub/internal/server/safeguards"
	"github.com/looplj/axonhub/internal/server/scheduler"
	"github.com/looplj/axonhub/internal/server/video_storage"
	"github.com/looplj/axonhub/internal/tracing"
)

func New(config Config) *Server {
	if !config.Debug {
		gin.SetMode(gin.ReleaseMode)
	}

	engine := gin.New()
	serverLifetime := lifecycle.New()
	engine.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(serverLifetime.Attach(c.Request.Context()))
		c.Next()
	})

	// Gin trusts all proxies by default. Never inherit that unsafe default:
	// forwarded client IP headers must only be honored for explicitly configured
	// proxy networks, otherwise IP access controls and API-key IP restrictions
	// can be bypassed with a forged request header.
	if err := engine.SetTrustedProxies(config.TrustedProxies); err != nil {
		panic(fmt.Errorf("invalid server.trusted_proxies: %w", err))
	}

	// Set max multipart memory for file uploads (e.g., backup restore).
	// Default 32 MB may be insufficient for large backup files.
	if config.MaxMultipartMemory > 0 {
		engine.MaxMultipartMemory = int64(config.MaxMultipartMemory)
	}

	engine.Use(middleware.Recovery())

	return &Server{
		Config:   config,
		Engine:   engine,
		lifetime: serverLifetime,
	}
}

type Server struct {
	*gin.Engine

	Config   Config
	server   *http.Server
	lifetime *lifecycle.Manager
}

func (srv *Server) Start(ctx context.Context, onFailure func(error)) error {
	cfg := srv.Config.HTTPS
	if err := cfg.Validate(srv.Config.Port); err != nil {
		return err
	}
	addr := listenAddr(srv.Config.Host, srv.Config.Port)
	srv.server = &http.Server{
		Addr:         addr,
		Handler:      mountBasePath(srv.Config.BasePath, srv.Engine),
		ReadTimeout:  srv.Config.ReadTimeout,
		WriteTimeout: srv.Config.writeTimeout(),
	}
	var lc net.ListenConfig
	var secure net.Listener
	if cfg.Enabled {
		cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return fmt.Errorf("load server.https certificate: %w", err)
		}
		// Serve and ServeTLS share net/http's one-time HTTP/2 setup. Advertise
		// h2 explicitly so Serve also installs it when the HTTP listener wins.
		srv.server.TLSConfig = &tls.Config{
			MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert},
			NextProtos: []string{"h2", "http/1.1"},
		}
		secure, err = lc.Listen(ctx, "tcp", listenAddr(srv.Config.Host, cfg.Port))
		if err != nil {
			return fmt.Errorf("listen HTTPS: %w", err)
		}
	}
	plain, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		if secure != nil {
			_ = secure.Close()
		}
		return fmt.Errorf("listen HTTP: %w", err)
	}
	serve := func(ln net.Listener, https bool) {
		defer func() {
			if recovered := recover(); recovered != nil {
				onFailure(fmt.Errorf("HTTP server panic: %v", recovered))
			}
		}()
		var err error
		if https {
			err = srv.server.ServeTLS(ln, "", "")
		} else {
			err = srv.server.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			onFailure(err)
		}
	}
	srv.server.Addr = plain.Addr().String()
	log.Info(ctx, "HTTP listening", log.String("addr", srv.server.Addr))
	go serve(plain, false)
	if secure != nil {
		log.Info(ctx, "HTTPS listening", log.String("addr", secure.Addr().String()))
		go serve(secure, true)
	}
	return nil
}

// listenAddr is the address passed to net.Listen. JoinHostPort brackets an
// IPv6 host, so "::1" listens on "[::1]:port".
func listenAddr(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func (srv *Server) Shutdown(ctx context.Context) error {
	if srv.lifetime != nil {
		srv.lifetime.Shutdown(context.Cause(ctx))
	}
	if srv.server == nil {
		return nil
	}
	return srv.server.Shutdown(ctx)
}

func Run(opts ...fx.Option) {
	constructors := []any{
		openapi.NewGraphqlHandlers,
		gql.NewGraphqlHandlers,
		gc.NewWorker,
		New,
		NewIPAccessControlRuntime,
	}

	app := fx.New(
		append([]fx.Option{
			fx.NopLogger,
			fx.Provide(constructors...),
			dependencies.Module,
			scheduler.Module,
			biz.Module,
			orchestrator.Module,
			events.Module,
			plugin.Module,
			backup.Module,
			video_storage.Module,
			api.Module,
			fx.Provide(fx.Annotate(func(cfg Config) string { return cfg.PublicURL }, fx.ResultTags(`name:"public_url"`))),
			fx.Provide(func(cfg Config) safeguards.Config { return cfg.Safeguards }),
			fx.Provide(func(cfg Config) realtime.Config { return cfg.Realtime }),
			fx.Provide(func(cfg Config) api.SSEKeepAliveConfig {
				return api.SSEKeepAliveConfig{
					Enabled:  cfg.SSEKeepAlive.Enabled,
					Interval: cfg.SSEKeepAlive.Interval,
				}
			}),
			fx.Invoke(func(cfg log.Config) {
				log.SetGlobalConfig(cfg)
				tracing.SetupLogger(log.GetGlobalLogger())
				slog.SetDefault(log.GetGlobalLogger().AsSlog())
			}),
			fx.Invoke(func(usageLogSvc *biz.UsageLogService) {
				usageLogSvc.OnUsageLogCreated = gql.InvalidateAllTimeTokenStatsCache
			}),
			fx.Invoke(func(cfg Config) {
				if cfg.Dashboard.AllTimeTokenStatsSoftTTL > 0 && cfg.Dashboard.AllTimeTokenStatsHardTTL > 0 {
					gql.SetTokenStatsCacheTTL(cfg.Dashboard.AllTimeTokenStatsSoftTTL, cfg.Dashboard.AllTimeTokenStatsHardTTL)
				}
			}),
			fx.Invoke(func(lc fx.Lifecycle, worker *gc.Worker, s *scheduler.Scheduler) {
				lc.Append(fx.Hook{
					OnStart: func(ctx context.Context) error {
						return worker.RegisterScheduledTasks(ctx, s)
					},
				})
			}),
			fx.Invoke(SetupRoutes),
			fx.Invoke(registerPprof),
		}, opts...)...,
	)
	app.Run()
}
