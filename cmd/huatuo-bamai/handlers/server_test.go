// Copyright 2026 The HuaTuo Authors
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
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	nodeprofiling "github.com/ccfos/huatuo/internal/nodeagent/profiling"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/server"
	"github.com/ccfos/huatuo/internal/toolstream"
)

func TestNodeRouterTokenAuthentication(t *testing.T) {
	nodeHandler := newTestNodeAPIHandler(t, time.Second)
	nodeHandler.containerByID = func(string) (*pod.Container, error) { return nil, nil }
	baseURL := startNodeAPIServer(t, nodeHandler)

	tests := []struct {
		name       string
		path       string
		token      string
		wantStatus int
	}{
		{name: "public readiness", path: "/readyz", wantStatus: http.StatusNoContent},
		{
			name:       "public container metadata",
			path:       "/v1/containers/" + testContainerID,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "missing token",
			path:       "/v1/operations/job-1",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "invalid token",
			path:       "/v1/operations/job-1",
			token:      "other-secret",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "valid token",
			path:       "/v1/operations/job-1",
			token:      "node-secret",
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := nodeRequestStatus(t, baseURL+tt.path, tt.token)
			if status != tt.wantStatus {
				t.Fatalf("GET %s status = %d, want %d", tt.path, status, tt.wantStatus)
			}
		})
	}
}

func startNodeAPIServer(t *testing.T, nodeHandler *NodeAPIHandler) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("Close() listener error = %v", err)
	}

	server, err := newHTTPServer(&ServerOptions{BearerToken: "node-secret"}, nodeHandler)
	if err != nil {
		t.Fatalf("newHTTPServer() error = %v", err)
	}
	if err := server.Start(addr); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			t.Errorf("Shutdown() error = %v", err)
		}
	})
	return "http://" + addr
}

func nodeRequestStatus(t *testing.T, url, token string) int {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET %s error = %v", url, err)
	}
	defer response.Body.Close()
	return response.StatusCode
}

func TestHealthzCapabilitiesHeader(t *testing.T) {
	dir := t.TempDir()
	newBin := filepath.Join(dir, "profiler-new")
	if err := os.WriteFile(newBin, []byte("#!/bin/sh\necho '--spec multi'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin := filepath.Join(dir, "profiler-old")
	if err := os.WriteFile(oldBin, []byte("#!/bin/sh\necho '--type cpu'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr, err := operation.NewManager(operation.Config{
		MaxConcurrent: 4,
		Lifecycle: operation.LifecyclePolicy{
			LaunchTimeout:           time.Second,
			StopGracePeriod:         time.Second,
			FinalizationTimeout:     time.Second,
			TerminalRetentionPeriod: time.Minute,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	ts, err := toolstream.NewServer(filepath.Join(dir, "ts.sock"))
	if err != nil {
		t.Fatal(err)
	}

	makeSvc := func(bin string) *nodeprofiling.Service {
		svc, err := nodeprofiling.NewService(mgr, &nodeprofiling.Config{
			ProfilerPath:            bin,
			ToolstreamSocketPath:    filepath.Join(dir, "ts.sock"),
			NodeAPIAddress:          "127.0.0.1:19704",
			ToolDir:                 dir,
			AggregationInterval:     10 * time.Second,
			MaxConcurrentProcesses:  4,
			CommandOutputLimitBytes: 4096,
			ToolstreamServer:        ts,
		})
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}

	for _, tc := range []struct {
		name       string
		bin        string
		wantHeader string
	}{
		{name: "supports multi_native", bin: newBin, wantHeader: "multi_native"},
		{name: "legacy profiler", bin: oldBin, wantHeader: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := listener.Addr().String()
			_ = listener.Close()

			s := server.NewServer(&server.Config{})
			s.MustRegisterRoutes("", []server.Route{healthzRoute(&ServerOptions{ProfilingService: makeSvc(tc.bin)})})
			if err := s.Start(addr); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = s.Shutdown(shutdownCtx)
			})

			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Get("http://" + addr + "/healthz")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get("X-Huatuo-Capabilities"); got != tc.wantHeader {
				t.Fatalf("X-Huatuo-Capabilities = %q, want %q", got, tc.wantHeader)
			}
		})
	}
}
