// Package httpserver wraps net/http with configurable timeouts and graceful shutdown.
package httpserver

import (
	"context"
	"log"
	"net/http"

	"npm-auto-proxy/internal/config"
	"npm-auto-proxy/internal/proxy"
)

// Server is the HTTP front-end that dispatches requests to the proxy router.
type Server struct {
	cfg    *config.Config
	router *proxy.Router
	server *http.Server
}

// New creates a server bound to the given config and router.
// Constructing http.Server eagerly avoids a data race between Start and Shutdown
// when a shutdown signal arrives during startup.
func New(cfg *config.Config, router *proxy.Router) *Server {
	return &Server{
		cfg:    cfg,
		router: router,
		server: &http.Server{
			Addr:              cfg.HTTPAddr(),
			Handler:           router,
			ReadHeaderTimeout: cfg.ReadHeaderTimeoutDur(),
			ReadTimeout:       cfg.ReadTimeoutDur(),
			WriteTimeout:      cfg.WriteTimeoutDur(),
			IdleTimeout:       cfg.IdleTimeoutDur(),
		},
	}
}

// Start listens and serves until Shutdown is called. It blocks the caller.
func (s *Server) Start() error {
	log.Printf("http: listening on %s", s.server.Addr)
	err := s.server.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// Shutdown gracefully stops the server, waiting for in-flight requests.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.server.Shutdown(ctx)
}
