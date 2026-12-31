// Copyright 2025, 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package handlers

import (
	"fmt"
	"strings"
	"time"

	nodeapi "github.com/ccfos/huatuo/apis/v1/node"
	"github.com/ccfos/huatuo/cmd/huatuo-bamai/config"
	nodecloudevents "github.com/ccfos/huatuo/internal/nodeagent/cloudevents"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	nodeprofiling "github.com/ccfos/huatuo/internal/nodeagent/profiling"
	nodetracing "github.com/ccfos/huatuo/internal/nodeagent/tracing"
	"github.com/ccfos/huatuo/internal/server"
	"github.com/ccfos/huatuo/internal/server/response"
	"github.com/ccfos/huatuo/internal/version"

	httpGin "github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// ServerOptions groups the dependencies required to start the HTTP server.
type ServerOptions struct {
	Addr              string
	BearerToken       string
	OperationManager  *operation.Manager
	ProfilingService  *nodeprofiling.Service
	TracingService    *nodetracing.Service
	CloudEvents       *nodecloudevents.Service
	KeepAliveInterval time.Duration
	PromReg           *prometheus.Registry
	VersionInfo       *version.Info
}

// Start starts the HTTP server with all handlers registered.
func Start(opts *ServerOptions) (*server.Server, error) {
	nodeHandler, err := NewNodeAPIHandler(&NodeAPIHandlerOptions{
		OperationManager:             opts.OperationManager,
		ProfilingService:             opts.ProfilingService,
		TracingService:               opts.TracingService,
		CloudEventsService:           opts.CloudEvents,
		EventStreamKeepAliveInterval: opts.KeepAliveInterval,
	})
	if err != nil {
		return nil, err
	}
	s, err := newHTTPServer(opts, nodeHandler)
	if err != nil {
		return nil, err
	}
	if err := s.Start(opts.Addr); err != nil {
		return nil, err
	}

	return s, nil
}

func healthzRoute(opts *ServerOptions) server.Route {
	return server.Route{
		Method: "GET",
		Path:   "/healthz",
		Handler: func(ctx *server.Context) error {
			if opts != nil {
				if caps := opts.ProfilingService.Capabilities(); len(caps) > 0 {
					ctx.Header("X-Huatuo-Capabilities", strings.Join(caps, ","))
				}
			}
			ctx.Status(200)
			return nil
		},
	}
}

func newHTTPServer(opts *ServerOptions, nodeHandler *NodeAPIHandler) (*server.Server, error) {
	cfg := &server.Config{
		EnablePProf: true,
		RateLimit: &server.RateLimitConfig{
			RequestsPerSecond: 200,
			Burst:             200,
		},
		EnableRetry: true,
		AuthTokens:  []string{opts.BearerToken},
		PublicPaths: []string{
			"/openapi.json",
			"/readyz",
			"/v1/containers/:container_id",
		},
		PromReg:     opts.PromReg,
		VersionInfo: opts.VersionInfo,
		ErrorStatusMapper: response.ChainHTTPStatusMappers(
			nodeapi.HTTPStatusForErrorCode,
			response.LegacyHTTPStatusForErrorCode,
		),
	}
	if config.HostCPURelease() {
		// The packaged endpoint serves only n9e host CPU operations.
		cfg.EnablePProf = false
		cfg.AuthTokens = nil
		s := server.NewServer(cfg)
		s.MustRegisterRoutes("/tasks", hostTaskRoutes(opts))
		s.MustRegisterRoutes("", []server.Route{healthzRoute(opts)})
		return s, nil
	}
	s := server.NewServer(cfg)
	errorHandlers := s.StrictErrorHandlers()
	strictHandler := nodeapi.NewStrictHandlerWithOptions(
		nodeHandler,
		nil,
		nodeapi.StrictGinServerOptions{
			RequestErrorHandlerFunc:  errorHandlers.RequestError,
			HandlerErrorFunc:         errorHandlers.HandlerError,
			ResponseErrorHandlerFunc: errorHandlers.ResponseError,
		},
	)
	if err := s.RegisterOpenAPIHandlers(nodeapi.OpenAPIJSON(), func(router httpGin.IRouter) {
		nodeapi.RegisterHandlers(router, strictHandler)
	}); err != nil {
		return nil, fmt.Errorf("register Node API handlers: %w", err)
	}

	return s, nil
}
