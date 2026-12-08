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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	dockerclient "github.com/docker/docker/client"
)

func TestRuntimeEndpointOnHost(t *testing.T) {
	host := t.TempDir()
	sock := "/run/k3s/containerd/containerd.sock"
	if err := os.MkdirAll(filepath.Join(host, filepath.Dir(sock)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, sock), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOST_MOUNT_PREFIX", "")
	if got := runtimeEndpointOnHost("unix://" + sock); got != "unix://"+sock {
		t.Fatalf("without a prefix got %q", got)
	}
	t.Setenv("HOST_MOUNT_PREFIX", host+"/")
	if got, want := runtimeEndpointOnHost("unix://"+sock), "unix://"+filepath.Join(host, sock); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := runtimeEndpointOnHost("unix:///run/missing.sock"); got != "unix:///run/missing.sock" {
		t.Fatalf("missing socket got %q", got)
	}
	if got, want := hostVisiblePath("/run/k3s/containerd"), filepath.Join(host, "/run/k3s/containerd"); got != want {
		t.Fatalf("state dir got %q, want %q", got, want)
	}
	if got := runtimeEndpointOnHost("tcp://127.0.0.1:1234"); got != "tcp://127.0.0.1:1234" {
		t.Fatalf("tcp endpoint got %q", got)
	}
}

func TestContainerInitPIDFallbackFindsK3sStateUnderHostPrefix(t *testing.T) {
	host := t.TempDir()
	id := "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25"
	dir := filepath.Join(host, "/run/k3s/containerd/io.containerd.runtime.v2.task/k8s.io", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.pid"), []byte("4242"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_MOUNT_PREFIX", host)

	initMu.Lock()
	saved := currContainerProvider
	currContainerProvider = containerProviderNoop
	initMu.Unlock()
	t.Cleanup(func() {
		initMu.Lock()
		currContainerProvider = saved
		initMu.Unlock()
	})

	pid, err := containerInitPIDByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if pid != 4242 {
		t.Fatalf("pid = %d", pid)
	}
}

func TestContainerInitPIDFallbackSkipsEmptyLocalStateDir(t *testing.T) {
	localState := t.TempDir()
	host := t.TempDir()
	id := "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25"
	hostTaskDir := filepath.Join(host, localState, "io.containerd.runtime.v2.task", "k8s.io", id)
	if err := os.MkdirAll(hostTaskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostTaskDir, "init.pid"), []byte("5353"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_MOUNT_PREFIX", host)

	oldDirs := containerdStateDirs
	containerdStateDirs = []string{localState}
	t.Cleanup(func() { containerdStateDirs = oldDirs })

	initMu.Lock()
	saved := currContainerProvider
	currContainerProvider = containerProviderNoop
	initMu.Unlock()
	t.Cleanup(func() {
		initMu.Lock()
		currContainerProvider = saved
		initMu.Unlock()
	})

	pid, err := containerInitPIDByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if pid != 5353 {
		t.Fatalf("pid = %d, want 5353", pid)
	}
}

func TestContainerInitPIDInitializedProviderSkipsEmptyLocalStateDir(t *testing.T) {
	localState := t.TempDir()
	host := t.TempDir()
	id := "b12508996e52dfaf2dad08db7329f470bbe8993dbdbcb1be4f69b1b7c5d0bc25"
	hostTaskDir := filepath.Join(host, localState, "io.containerd.runtime.v2.task", "k8s.io", id)
	if err := os.MkdirAll(hostTaskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostTaskDir, "init.pid"), []byte("6464"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_MOUNT_PREFIX", host)

	initMu.Lock()
	savedProvider, savedState := currContainerProvider, containerdStateDir
	currContainerProvider, containerdStateDir = containerProviderContainerd, localState
	initMu.Unlock()
	t.Cleanup(func() {
		initMu.Lock()
		currContainerProvider, containerdStateDir = savedProvider, savedState
		initMu.Unlock()
	})

	for name, resolve := range map[string]func(string) (int, error){"containerInitPid": containerInitPid, "containerInitPIDByID": containerInitPIDByID} {
		pid, err := resolve(id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if pid != 6464 {
			t.Fatalf("%s: pid = %d, want 6464", name, pid)
		}
	}
}

func TestKubeletConfigFileDefaultReadsUnderHostMountPrefix(t *testing.T) {
	host := t.TempDir()
	local := filepath.Join(t.TempDir(), "kubelet", "config.yaml")
	if err := os.MkdirAll(filepath.Join(host, filepath.Dir(local)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, local), []byte("cgroupDriver: systemd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := kubeletDefaultConfigPath
	kubeletDefaultConfigPath = []string{local}
	t.Cleanup(func() { kubeletDefaultConfigPath = old })

	t.Setenv("HOST_MOUNT_PREFIX", "")
	if _, err := kubeletConfigFileDefault(); err == nil {
		t.Fatal("found a config that only exists under the host prefix")
	}
	t.Setenv("HOST_MOUNT_PREFIX", host)
	config, err := kubeletConfigFileDefault()
	if err != nil {
		t.Fatal(err)
	}
	if config.CgroupDriver != "systemd" {
		t.Fatalf("cgroupDriver = %q, want systemd", config.CgroupDriver)
	}
}

func TestDockerHostFindsDefaultSocketUnderHostPrefix(t *testing.T) {
	host := t.TempDir()
	sock := strings.TrimPrefix(dockerclient.DefaultDockerHost, "unix://")
	if err := os.MkdirAll(filepath.Join(host, filepath.Dir(sock)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, sock), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DOCKER_HOST", "")
	t.Setenv("HOST_MOUNT_PREFIX", "")
	if got := dockerHost(); got != dockerclient.DefaultDockerHost {
		t.Fatalf("without a prefix got %q", got)
	}
	t.Setenv("HOST_MOUNT_PREFIX", host)
	if got, want := dockerHost(), "unix://"+filepath.Join(host, sock); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.1:2375")
	if got := dockerHost(); got != "tcp://10.0.0.1:2375" {
		t.Fatalf("DOCKER_HOST must win, got %q", got)
	}
}

func TestDockerHostResolvesAbsoluteSymlinkUnderHostPrefix(t *testing.T) {
	host := t.TempDir()
	// Mirror Debian/RHEL where /var/run is an absolute symlink to /run.
	if err := os.MkdirAll(filepath.Join(host, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(host, "var"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/run", filepath.Join(host, "var", "run")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "run", "docker.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DOCKER_HOST", "")
	t.Setenv("HOST_MOUNT_PREFIX", host)
	if got, want := dockerHost(), "unix://"+filepath.Join(host, "run", "docker.sock"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Relative symlink (/var/run2 -> ../run) with non-canonical HOST_MOUNT_PREFIX ("//" + host + "//").
	if err := os.Symlink("../run", filepath.Join(host, "var", "run2")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_MOUNT_PREFIX", "//"+host+"//")
	if got, want := hostVisiblePath("/var/run2/docker.sock"), filepath.Join(host, "run", "docker.sock"); got != want {
		t.Fatalf("relative symlink under messy prefix got %q, want %q", got, want)
	}

	// Symlink chain exceeding 16 hops must not return an unresolved symlink that escapes host.
	outside := t.TempDir()
	escapeTarget := filepath.Join(outside, "escaped.sock")
	if err := os.WriteFile(escapeTarget, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(host, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(escapeTarget, filepath.Join(host, "deep", "hop17")); err != nil {
		t.Fatal(err)
	}
	for i := 16; i >= 0; i-- {
		if err := os.Symlink(fmt.Sprintf("hop%d", i+1), filepath.Join(host, "deep", fmt.Sprintf("hop%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOST_MOUNT_PREFIX", host)
	if got := hostVisiblePath("/deep/hop0"); got != "/deep/hop0" {
		t.Fatalf("excessive symlink chain resolved to %q, want original unprefixed path without escaping", got)
	}
}

func TestInitContainerdProviderEnvFallsBackToAllStateDirs(t *testing.T) {
	// Absolute paths that never exist on the test machine, so a real local
	// /run/containerd or /run/k3s/containerd cannot influence the result.
	stateA := "/huatuo-test-absent/containerd-a"
	stateB := "/huatuo-test-absent/containerd-b"
	id := strings.Repeat("b", 64)
	host := t.TempDir()
	for _, dir := range []string{stateA, stateB} {
		if err := os.MkdirAll(filepath.Join(host, dir, "io.containerd.runtime.v2.task", "k8s.io"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Only the second instance owns the container.
	taskDir := filepath.Join(host, stateB, "io.containerd.runtime.v2.task", "k8s.io", id)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "init.pid"), []byte("4242"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_MOUNT_PREFIX", host)

	oldEndpoint := kubeletRuntimeEndpoint
	kubeletRuntimeEndpoint = "unix://" + filepath.Join(t.TempDir(), "missing.sock")
	t.Cleanup(func() { kubeletRuntimeEndpoint = oldEndpoint })

	oldDirs := containerdStateDirs
	containerdStateDirs = []string{stateA, stateB}
	t.Cleanup(func() { containerdStateDirs = oldDirs })

	initMu.Lock()
	savedProvider, savedState := currContainerProvider, containerdStateDir
	currContainerProvider, containerdStateDir = containerProviderNoop, ""
	initMu.Unlock()
	t.Cleanup(func() {
		initMu.Lock()
		currContainerProvider, containerdStateDir = savedProvider, savedState
		initMu.Unlock()
	})

	if err := initContainerdProviderEnv(); err != nil {
		t.Fatalf("initContainerdProviderEnv() error = %v, want fallback success", err)
	}
	if currContainerProvider != containerProviderContainerd || containerdStateDir != "" {
		t.Fatalf("fallback state: provider=%q stateDir=%q, want containerd with unpinned state dir",
			currContainerProvider, containerdStateDir)
	}
	// Both lookup entry points must find the container in the second instance
	// even though the first instance also has a k8s.io task directory.
	for name, resolve := range map[string]func(string) (int, error){
		"containerInitPid":     containerInitPid,
		"containerInitPIDByID": containerInitPIDByID,
	} {
		pid, err := resolve(id)
		if err != nil || pid != 4242 {
			t.Fatalf("%s() = %d, %v; want 4242", name, pid, err)
		}
	}

	// A regular file at k8s.io is not a task dir: the CRI error is returned
	// and provider state is left untouched for later retries.
	fileHost := t.TempDir()
	fileTasksParent := filepath.Join(fileHost, stateA, "io.containerd.runtime.v2.task")
	if err := os.MkdirAll(fileTasksParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileTasksParent, "k8s.io"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_MOUNT_PREFIX", fileHost)
	initMu.Lock()
	currContainerProvider, containerdStateDir = containerProviderNoop, ""
	initMu.Unlock()
	if err := initContainerdProviderEnv(); err == nil {
		t.Fatal("initContainerdProviderEnv() = nil, want CRI error when no valid task dir exists")
	}
	if currContainerProvider != containerProviderNoop || containerdStateDir != "" {
		t.Fatalf("failed fallback mutated state: provider=%q stateDir=%q", currContainerProvider, containerdStateDir)
	}
}
