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

package pod

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	dockerclient "github.com/docker/docker/client"
	k8sremote "k8s.io/cri-client/pkg"

	"github.com/ccfos/huatuo/internal/log"
)

// containerProvider identifies the container runtime in use on the node.
type containerProvider string

const (
	containerProviderNoop       containerProvider = ""
	containerProviderDocker     containerProvider = "docker"
	containerProviderContainerd containerProvider = "containerd"
)

var (
	initMu                sync.Mutex
	currContainerProvider containerProvider

	dockerRootDir      string
	containerdStateDir string
	dockerAPIVersion   string
)

// containerProviderFrom parses the runtime prefix from a container ID (e.g. "docker", "containerd").
func containerProviderFrom(s string) (containerProvider, error) {
	p := containerProvider(s)
	switch p {
	case containerProviderDocker, containerProviderContainerd:
		return p, nil
	default:
		return containerProviderNoop, fmt.Errorf("invalid container provider: %s", s)
	}
}

// initContainerProviderEnv initializes the runtime environment on first call.
// On failure the provider remains unset so a subsequent call with a valid prefix can succeed.
// After successful init, mismatched prefixes are rejected to tolerate stale PodStatus entries.
func initContainerProviderEnv(provider containerProvider, apiVersion string) error {
	initMu.Lock()
	defer initMu.Unlock()

	if currContainerProvider != containerProviderNoop {
		if provider == currContainerProvider {
			return nil
		}
		return fmt.Errorf("container provider mismatch: initialized as %q, rejecting stale %q prefix", currContainerProvider, provider)
	}

	switch provider {
	case containerProviderDocker:
		return initDockerProviderEnv(apiVersion)
	case containerProviderContainerd:
		return initContainerdProviderEnv()
	default:
		return fmt.Errorf("invalid container provider: %q", provider)
	}
}

func initDockerProviderEnv(apiVersion string) error {
	client, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithHost(dockerHost()), dockerclient.WithVersion(apiVersion))
	if err != nil {
		return fmt.Errorf("create docker client: %w", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	info, err := client.Info(ctx)
	if err != nil {
		return fmt.Errorf("get docker info: %w", err)
	}

	dockerRootDir = info.DockerRootDir
	currContainerProvider = containerProviderDocker
	return nil
}

// resolveUnderHostRoot joins an absolute host path under prefix, re-anchoring
// absolute symlinks (such as /var/run -> /run on Debian/RHEL) back under prefix
// instead of letting them escape into the container's own filesystem.
func resolveUnderHostRoot(prefix, hostPath string) (string, bool) {
	prefix = cleanHostMountPrefix(prefix)
	if prefix == "" || !filepath.IsAbs(hostPath) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(filepath.Clean(hostPath), "/"), "/")
	cur := prefix
	for hops := 0; len(parts) > 0; {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(cur, part)
		fi, err := os.Lstat(next)
		if err != nil {
			return filepath.Join(append([]string{next}, parts...)...), true
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		hops++
		if hops > 16 {
			return "", false
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", false
		}
		var targetParts []string
		if filepath.IsAbs(target) {
			cur = prefix
			targetParts = strings.Split(strings.TrimPrefix(filepath.Clean(target), "/"), "/")
		} else {
			rel := strings.TrimPrefix(filepath.Clean("/"+filepath.Join(strings.TrimPrefix(cur, prefix), target)), "/")
			cur = prefix
			targetParts = strings.Split(rel, "/")
		}
		parts = append(targetParts, parts...)
	}
	return cur, true
}

func cleanHostMountPrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !filepath.IsAbs(raw) {
		return ""
	}
	cleaned := filepath.Clean(raw)
	if cleaned == "/" {
		return ""
	}
	return cleaned
}

func hostPathCandidates(p string) []string {
	prefix := cleanHostMountPrefix(os.Getenv("HOST_MOUNT_PREFIX"))
	if prefix == "" || !filepath.IsAbs(p) {
		return []string{p}
	}
	if resolved, ok := resolveUnderHostRoot(prefix, p); ok {
		return []string{p, resolved}
	}
	return []string{p}
}

// hostVisiblePath maps a host path into a container mounting the host root at HOST_MOUNT_PREFIX.
func hostVisiblePath(p string) string {
	for _, candidate := range hostPathCandidates(p) {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return p
}

// runtimeEndpointOnHost applies hostVisiblePath to a unix socket endpoint.
func runtimeEndpointOnHost(endpoint string) string {
	if socket, ok := strings.CutPrefix(endpoint, "unix://"); ok {
		return "unix://" + hostVisiblePath(socket)
	}
	return endpoint
}

// dockerHost honors DOCKER_HOST, else looks for the default socket under HOST_MOUNT_PREFIX too.
func dockerHost() string {
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		return host
	}
	return runtimeEndpointOnHost(dockerclient.DefaultDockerHost)
}

func initContainerdProviderEnv() error {
	stateDir, criErr := containerdStateDirFromCRI()
	if criErr != nil {
		// Older Kubernetes (< 1.27) lacks containerRuntimeEndpoint in /configz,
		// and containerd 1.4/1.5 only serves CRI v1alpha2 (returning Unimplemented
		// for CRI v1). Fall back to the known containerd task directories.
		if !hasContainerdTaskDir() {
			return criErr
		}
		// Keep stateDir empty so lookups scan every known state dir instead of
		// pinning one when several containerd instances coexist on the host.
		stateDir = ""
		log.WithError(criErr).Warn("CRI v1 status unavailable; scanning known containerd state dirs")
	}

	containerdStateDir = stateDir
	currContainerProvider = containerProviderContainerd
	return nil
}

func containerdStateDirFromCRI() (string, error) {
	client, err := k8sremote.NewRemoteRuntimeService(runtimeEndpointOnHost(kubeletRuntimeEndpoint), 5*time.Second, nil, nil)
	if err != nil {
		return "", fmt.Errorf("create containerd client: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	status, err := client.Status(ctx, true)
	if err != nil {
		return "", fmt.Errorf("get containerd status: %w", err)
	}

	config := struct {
		StateDir string `json:"stateDir"`
	}{}
	if err := json.Unmarshal([]byte(status.Info["config"]), &config); err != nil {
		return "", fmt.Errorf("unmarshal containerd config: %w", err)
	}

	return path.Dir(config.StateDir), nil
}

func hasContainerdTaskDir() bool {
	for _, dir := range containerdStateDirs {
		for _, candidate := range hostPathCandidates(dir) {
			tasksDir := filepath.Join(candidate, "io.containerd.runtime.v2.task", "k8s.io")
			if fi, err := os.Stat(tasksDir); err == nil && fi.IsDir() {
				return true
			}
		}
	}
	return false
}
