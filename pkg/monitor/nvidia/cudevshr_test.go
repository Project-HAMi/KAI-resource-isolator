/*
Copyright The HAMi Authors.
SPDX-License-Identifier: Apache-2.0
*/

package nvidia

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	v0 "github.com/Project-HAMi/kai-resource-isolator/pkg/monitor/nvidia/v0"
	v1 "github.com/Project-HAMi/kai-resource-isolator/pkg/monitor/nvidia/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

func TestIsGPUSharingPod(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{name: "nil", pod: nil, want: false},
		{name: "no annotations", pod: &corev1.Pod{}, want: false},
		{
			name: "gpu-fraction",
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				GPUFractionAnnotation: "0.5",
			}}},
			want: true,
		},
		{
			name: "gpu-memory",
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				GPUMemoryAnnotation: "2048",
			}}},
			want: true,
		},
		{
			name: "unrelated annotation",
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				"foo": "bar",
			}}},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsGPUSharingPod(tt.pod); got != tt.want {
				t.Fatalf("IsGPUSharingPod() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseCacheDirName(t *testing.T) {
	tests := []struct {
		name          string
		dir           string
		wantUID       string
		wantContainer string
		wantOK        bool
	}{
		{name: "simple", dir: "abc-uid_cuda", wantUID: "abc-uid", wantContainer: "cuda", wantOK: true},
		{name: "container with underscore", dir: "abc-uid_my_ctr", wantUID: "abc-uid", wantContainer: "my_ctr", wantOK: true},
		{name: "missing separator", dir: "nouid", wantOK: false},
		{name: "empty container", dir: "uid_", wantOK: false},
		{name: "empty uid", dir: "_ctr", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uid, ctr, ok := parseCacheDirName(tt.dir)
			if ok != tt.wantOK {
				t.Fatalf("ok=%v want %v", ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if uid != tt.wantUID || ctr != tt.wantContainer {
				t.Fatalf("got (%q,%q) want (%q,%q)", uid, ctr, tt.wantUID, tt.wantContainer)
			}
		})
	}
}

// writeV1UsageCache writes containers/{name}/usage.cache the way HAMi-core #219 does.
func writeV1UsageCache(t *testing.T, containersRoot, dirName string, initialized bool) string {
	t.Helper()
	dir := filepath.Join(containersRoot, dirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("failed to create cache dir: %v", err)
	}
	path := filepath.Join(dir, usageCacheFileName)
	buf := make([]byte, v1.SpecSize())
	if initialized {
		binary.LittleEndian.PutUint32(buf[0:], uint32(SharedRegionMagicFlag))
		binary.LittleEndian.PutUint32(buf[4:], 1)
		binary.LittleEndian.PutUint32(buf[8:], 2)
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatalf("failed to write cache image %s: %v", path, err)
	}
	return dir
}

func unmap(t *testing.T, usage *ContainerUsage) {
	t.Helper()
	if usage == nil {
		return
	}
	if err := syscall.Munmap(usage.data); err != nil {
		t.Errorf("failed to munmap test cache: %v", err)
	}
}

func newTestLister(t *testing.T, containerPath string, pods ...*corev1.Pod) *ContainerLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, pod := range pods {
		if err := indexer.Add(pod); err != nil {
			t.Fatalf("failed to seed pod indexer: %v", err)
		}
	}
	return &ContainerLister{
		containerPath: containerPath,
		containers:    make(map[string]*ContainerUsage),
		nodeName:      "gpu-node-1",
		podLister:     corelisters.NewPodLister(indexer),
		stopCh:        make(chan struct{}),
	}
}

func podWithUID(uid string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "job-" + uid,
		Namespace: "team-a",
		UID:       types.UID(uid),
	}}
}

// TestLoadCacheDirUsageCache covers HAMi-core #219: libvgpu writes
// containers/{podUID}_{containerName}/usage.cache.
func TestLoadCacheDirUsageCache(t *testing.T) {
	root := t.TempDir()
	dir := writeV1UsageCache(t, root, "uid-1_trainer", true)

	usage, err := loadCacheDir(dir)
	if err != nil {
		t.Fatalf("loadCacheDir() error = %v", err)
	}
	if usage == nil || usage.Info == nil {
		t.Fatal("expected usage.cache to be mapped")
	}
	defer unmap(t, usage)

	if got := usage.Info.DeviceNum(); got != 0 {
		t.Errorf("DeviceNum() = %d, want 0 for a freshly initialised region", got)
	}
}

// TestLoadCacheDirReadOnly: the cache dir is writable by every workload, so
// the monitor maps caches read-only and refuses a symlinked usage.cache.
func TestLoadCacheFileLegacyV0(t *testing.T) {
	path := filepath.Join(t.TempDir(), usageCacheFileName)
	buf := make([]byte, legacyV0CacheSize)
	binary.LittleEndian.PutUint32(buf, uint32(SharedRegionMagicFlag))
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
	usage, err := loadCacheFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unmap(t, usage)
	if _, ok := usage.Info.(v0.Spec); !ok {
		t.Errorf("a %d byte cache was read as %T, want v0.Spec", legacyV0CacheSize, usage.Info)
	}
}

func TestLoadCacheDirReadOnly(t *testing.T) {
	root := t.TempDir()
	dir := writeV1UsageCache(t, root, "uid-1_trainer", true)
	if err := os.Chmod(filepath.Join(dir, usageCacheFileName), 0o400); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		usage, err := loadCacheDir(dir)
		if err != nil || usage == nil {
			t.Fatalf("loadCacheDir() on a read-only cache = %v, %v", usage, err)
		}
		unmap(t, usage)
	}

	target := writeV1UsageCache(t, root, "uid-2_other", true)
	link := filepath.Join(root, "uid-3_trainer")
	if err := os.MkdirAll(link, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, usageCacheFileName), filepath.Join(link, usageCacheFileName)); err != nil {
		t.Fatal(err)
	}
	if usage, err := loadCacheDir(link); err == nil {
		unmap(t, usage)
		t.Fatal("loadCacheDir() followed a symlinked usage.cache")
	}
}

func TestLoadCacheDirNotReady(t *testing.T) {
	root := t.TempDir()

	emptyDir := filepath.Join(root, "uid-1_trainer")
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatalf("failed to create cache dir: %v", err)
	}

	uninitialized := writeV1UsageCache(t, root, "uid-2_trainer", false)

	tooSmallDir := filepath.Join(root, "uid-3_trainer")
	if err := os.MkdirAll(tooSmallDir, 0o700); err != nil {
		t.Fatalf("failed to create cache dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tooSmallDir, usageCacheFileName), []byte{1, 2}, 0o600); err != nil {
		t.Fatalf("failed to write short cache file: %v", err)
	}

	tests := []struct {
		name string
		path string
	}{
		{name: "directory without usage.cache", path: emptyDir},
		{name: "cache file without magic", path: uninitialized},
		{name: "cache file not sized yet", path: tooSmallDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage, err := loadCacheDir(tt.path)
			if err != nil {
				t.Fatalf("loadCacheDir() error = %v, want nil so Update retries later", err)
			}
			if usage != nil {
				unmap(t, usage)
				t.Fatal("expected no usage for an uninitialised cache")
			}
		})
	}
}

// TestLoadCacheDirTruncated guards the unsafe cast: a region shorter than the
// struct must be rejected instead of read past the end of the mapping.
func TestLoadCacheDirTruncated(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "uid-1_trainer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("failed to create cache dir: %v", err)
	}
	buf := make([]byte, 4096)
	binary.LittleEndian.PutUint32(buf[0:], uint32(SharedRegionMagicFlag))
	binary.LittleEndian.PutUint32(buf[4:], 1)
	if err := os.WriteFile(filepath.Join(dir, usageCacheFileName), buf, 0o600); err != nil {
		t.Fatalf("failed to write truncated cache: %v", err)
	}

	usage, err := loadCacheDir(dir)
	if usage != nil {
		unmap(t, usage)
		t.Fatal("expected a truncated cache to be rejected")
	}
	if err == nil || !strings.Contains(err.Error(), "shared region needs") {
		t.Fatalf("loadCacheDir() error = %v, want a truncated shared region error", err)
	}
}

// An unknown major version must be reported without touching the header after
// the mapping is gone: a workload controls this file.
func TestLoadCacheFileUnknownVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), usageCacheFileName)
	buf := make([]byte, 12)
	binary.LittleEndian.PutUint32(buf[0:], uint32(SharedRegionMagicFlag))
	binary.LittleEndian.PutUint32(buf[4:], 2)
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
	usage, err := loadCacheFile(path)
	if usage != nil || err == nil || !strings.Contains(err.Error(), "version 2.0") {
		t.Fatalf("loadCacheFile() = %v, %v; want unknown version 2.0 error", usage, err)
	}
}

// A workload can truncate its own usage.cache after the monitor mapped it.
// Reading it must return an error, not kill the monitor with SIGBUS, and the
// next Update must reload the entry.
func TestReadSurvivesTruncatedCache(t *testing.T) {
	root := t.TempDir()
	writeV1UsageCache(t, root, "uid-1_trainer", true)
	lister := newTestLister(t, root, podWithUID("uid-1"))
	if err := lister.Update(); err != nil {
		t.Fatal(err)
	}
	usage := lister.containers["uid-1_trainer"]
	if usage == nil {
		t.Fatal("expected the cache to be mapped")
	}
	path := filepath.Join(root, "uid-1_trainer", usageCacheFileName)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	err := usage.Read(func() error {
		_ = usage.Info.DeviceNum()
		return nil
	})
	if err == nil || !usage.faulted {
		t.Fatalf("Read() on a truncated cache = %v, faulted=%v; want a fault error", err, usage.faulted)
	}

	writeV1UsageCache(t, root, "uid-1_trainer", true)
	if err := lister.Update(); err != nil {
		t.Fatal(err)
	}
	reloaded := lister.containers["uid-1_trainer"]
	if reloaded == nil || reloaded == usage || reloaded.faulted {
		t.Fatal("expected Update to reload the faulted cache")
	}
	if err := reloaded.Read(func() error { _ = reloaded.Info.DeviceNum(); return nil }); err != nil {
		t.Fatalf("Read() after reload: %v", err)
	}
	lister.dropContainer("uid-1_trainer")
}

// A FIFO in place of usage.cache must be refused without blocking Update.
func TestLoadCacheDirRejectsFIFO(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "uid-1_trainer")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, usageCacheFileName), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		usage, err := loadCacheDir(dir)
		unmap(t, usage)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("loadCacheDir() on a FIFO = %v, want a not a regular file error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("loadCacheDir() blocked on a FIFO")
	}
}

// An entry whose directory disappears, or whose usage.cache is replaced while
// the pod lives, must not keep serving the old mapping.
func TestUpdateDropsStaleEntries(t *testing.T) {
	root := t.TempDir()
	writeV1UsageCache(t, root, "uid-1_gone", true)
	writeV1UsageCache(t, root, "uid-1_replaced", true)
	lister := newTestLister(t, root, podWithUID("uid-1"))
	if err := lister.Update(); err != nil {
		t.Fatal(err)
	}
	old := lister.containers["uid-1_replaced"]
	if old == nil || lister.containers["uid-1_gone"] == nil {
		t.Fatal("expected both caches to be mapped")
	}

	if err := os.RemoveAll(filepath.Join(root, "uid-1_gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "uid-1_replaced", usageCacheFileName)); err != nil {
		t.Fatal(err)
	}
	writeV1UsageCache(t, root, "uid-1_replaced", true)
	if err := lister.Update(); err != nil {
		t.Fatal(err)
	}

	if _, ok := lister.containers["uid-1_gone"]; ok {
		t.Error("entry of a removed directory is still served")
	}
	if c := lister.containers["uid-1_replaced"]; c == nil || c == old {
		t.Error("replaced usage.cache was not reloaded")
	}
	for name := range lister.containers {
		lister.dropContainer(name)
	}
}

func TestUpdateDiscoversUsageCacheDirs(t *testing.T) {
	root := t.TempDir()
	writeV1UsageCache(t, root, "uid-1_trainer", true)
	writeV1UsageCache(t, root, "uid-2_sidecar", true)

	// Flat file from an older #219 draft must be ignored.
	if err := os.WriteFile(filepath.Join(root, "uid-3_flat"), []byte("x"), 0o600); err != nil {
		t.Fatalf("failed to write flat file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "not-a-cache"), []byte("x"), 0o600); err != nil {
		t.Fatalf("failed to write unrelated file: %v", err)
	}

	lister := newTestLister(t, root, podWithUID("uid-1"), podWithUID("uid-2"), podWithUID("uid-3"))
	if err := lister.Update(); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	t.Cleanup(func() {
		for name := range lister.containers {
			lister.dropContainer(name)
		}
	})

	got := map[string]string{}
	lister.WithContainers(func(containers map[string]*ContainerUsage) {
		for key, usage := range containers {
			got[key] = usage.PodUID + "/" + usage.ContainerName
		}
	})
	want := map[string]string{
		"uid-1_trainer": "uid-1/trainer",
		"uid-2_sidecar": "uid-2/sidecar",
	}
	if len(got) != len(want) {
		t.Fatalf("discovered caches = %v, want %v", got, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("cache %s = %q, want %q", key, got[key], value)
		}
	}
}

// TestUpdateRemovesOrphanCaches covers cleanup once the pod UID is gone and the
// cache dir is older than the resync grace window.
func TestParseResyncInterval(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"": 5 * time.Minute, "30s": 30 * time.Second, "x": 5 * time.Minute, "0": 5 * time.Minute, "0s": 5 * time.Minute, "-1m": 5 * time.Minute,
	} {
		if got := parseResyncInterval(v); got != want {
			t.Errorf("parseResyncInterval(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestUpdateRemovesOrphanCaches(t *testing.T) {
	root := t.TempDir()
	dir := writeV1UsageCache(t, root, "uid-gone_trainer", true)

	stale := time.Now().Add(-2 * resyncInterval)
	if err := os.Chtimes(dir, stale, stale); err != nil {
		t.Fatalf("failed to age %s: %v", dir, err)
	}

	lister := newTestLister(t, root)
	if err := lister.Update(); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("orphan cache %s still exists (stat err = %v)", dir, err)
	}
	lister.WithContainers(func(containers map[string]*ContainerUsage) {
		if len(containers) != 0 {
			t.Errorf("expected no tracked caches, got %d", len(containers))
		}
	})
}

// TestUpdateConcurrentWithReads is the regression test for the collector racing the
// refresh ticker: reads must be serialised with Update, which unmaps entries.
func TestUpdateConcurrentWithReads(t *testing.T) {
	root := t.TempDir()
	writeV1UsageCache(t, root, "uid-1_trainer", true)
	lister := newTestLister(t, root, podWithUID("uid-1"))
	t.Cleanup(func() {
		for name := range lister.containers {
			lister.dropContainer(name)
		}
	})

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 50 {
				if err := lister.Update(); err != nil {
					t.Errorf("Update() error = %v", err)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				lister.WithContainers(func(containers map[string]*ContainerUsage) {
					for _, usage := range containers {
						_ = usage.Info.DeviceNum()
					}
				})
			}
		}()
	}
	wg.Wait()
}

func TestStopIdempotent(_ *testing.T) {
	lister := &ContainerLister{stopCh: make(chan struct{})}
	lister.Stop()
	lister.Stop() // must not panic
}
