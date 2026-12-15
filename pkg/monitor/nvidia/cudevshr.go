/*
Copyright 2024 The HAMi Authors.
Copyright The HAMi Authors (KAI adaptations).
SPDX-License-Identifier: Apache-2.0

Ported from Project-HAMi/HAMi pkg/monitor/nvidia/cudevshr.go for kai-vgpu-monitor.
*/

// Package nvidia scans libvgpu shared-region caches on the node and correlates
// them with KAI GPU-sharing pods for kai-vgpu-monitor.
package nvidia

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	v0 "github.com/Project-HAMi/kai-resource-isolator/pkg/monitor/nvidia/v0"
	v1 "github.com/Project-HAMi/kai-resource-isolator/pkg/monitor/nvidia/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

const (
	// SharedRegionMagicFlag is written by libvgpu into the cache header
	// (MULTIPROCESS_SHARED_REGION_MAGIC_FLAG). Mismatched magic means the
	// file is not a valid shared region (or not yet initialized).
	SharedRegionMagicFlag = 19920718

	// NodeNameEnvName is the env var set to the Kubernetes node name
	// (usually via fieldRef spec.nodeName on the DaemonSet).
	NodeNameEnvName = "NODE_NAME"

	// GPUFractionAnnotation is the KAI annotation for a fractional GPU request.
	// Presence marks the pod as in-scope for container metrics.
	GPUFractionAnnotation = "gpu-fraction"
	// GPUMemoryAnnotation is the KAI annotation for a GPU memory request (MiB).
	// Presence marks the pod as in-scope for container metrics.
	GPUMemoryAnnotation = "gpu-memory"

	// legacyV0CacheSize is the exact file size written by pre-versioned libvgpu
	// (sizeof(shared_region_t) plus the trailing byte from lseek+write).
	legacyV0CacheSize = 1197897
)

// headerT is the leading bytes of a libvgpu cache (layout-compatible with C).
type headerT struct {
	initializedFlag int32
	majorVersion    int32
	minorVersion    int32
}

// UsageInfo reads libvgpu shared-memory cache fields.
// Implementations are the v0/v1 Spec overlays; keep struct layouts byte-identical
// to HAMi-core shared_region_t or mmap reads will be wrong.
type UsageInfo interface {
	DeviceNum() int
	DeviceMemoryContextSize(idx int) uint64
	DeviceMemoryModuleSize(idx int) uint64
	DeviceMemoryBufferSize(idx int) uint64
	DeviceMemoryTotal(idx int) uint64
	DeviceSmUtil(idx int) uint64
	IsValidUUID(idx int) bool
	DeviceUUID(idx int) string
	DeviceMemoryLimit(idx int) uint64
	LastKernelTime() int64
}

// ContainerUsage is one container's mmap'd libvgpu cache.
// data must be Munmap'd when the entry is removed; Info overlays data.
type ContainerUsage struct {
	PodUID        string
	ContainerName string
	data          []byte
	Info          UsageInfo
	// file identifies the mapped usage.cache, to notice when it is replaced.
	file os.FileInfo
	// faulted marks a mapping that faulted on read; Update reloads it.
	faulted bool
}

// Read runs fn, which reads Info, and turns a fault on the mapping into an
// error instead of a crash. The entry is then reloaded by the next Update.
// Callers hold the lister lock (WithContainers).
func (c *ContainerUsage) Read(fn func() error) error {
	var fnErr error
	if err := readMapping(func() { fnErr = fn() }); err != nil {
		c.faulted = true
		return fmt.Errorf("cache of %s/%s: %w", c.PodUID, c.ContainerName, err)
	}
	return fnErr
}

// readMapping runs fn and returns an error if it faults on a mapped cache.
// The workload owns usage.cache and can truncate it after it was mapped;
// touching a page past the new end then raises SIGBUS.
func readMapping(fn func()) (err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if r := recover(); r != nil {
			fault, ok := r.(interface{ Addr() uintptr })
			if !ok {
				panic(r)
			}
			err = fmt.Errorf("mapped cache faulted at %#x", fault.Addr())
		}
	}()
	fn()
	return nil
}

// ContainerLister tracks per-container caches under {mount}/containers/.
// Layout matches HAMi-core #219: {mount}/containers/{podUID}_{containerName}/usage.cache
type ContainerLister struct {
	containerPath string
	containers    map[string]*ContainerUsage
	mutex         sync.Mutex
	clientset     *kubernetes.Clientset
	nodeName      string

	informerFactory informers.SharedInformerFactory
	podInformer     cache.SharedIndexInformer
	podLister       corelisters.PodLister
	podListerSynced cache.InformerSynced
	stopCh          chan struct{}
	stopOnce        sync.Once
}

// resyncInterval is the pod-informer resync period and the grace window before
// deleting orphan cache dirs whose pod UID is gone. Override with HAMI_RESYNC_INTERVAL.
var resyncInterval = parseResyncInterval(os.Getenv("HAMI_RESYNC_INTERVAL"))

// parseResyncInterval falls back to the default for anything but a positive
// duration: without a grace window, Update would delete the cache dir of a pod
// that has started but is not in the informer yet.
func parseResyncInterval(v string) time.Duration {
	const def = 5 * time.Minute
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		klog.Warningf("Invalid HAMI_RESYNC_INTERVAL value: %s, using default %v", v, def)
		return def
	}
	return d
}

// MountPath returns the vGPU mount root from CONTAINER_VGPU_MOUNT or HOOK_PATH.
//
// Pay attention: prefer CONTAINER_VGPU_MOUNT (KAI chart). HOOK_PATH is an HAMi
// alias. Value must match webhook injection and the DaemonSet hostPath
// (default /usr/local/vgpu); caches are read from {MountPath}/containers.
func MountPath() (string, error) {
	if v := os.Getenv("CONTAINER_VGPU_MOUNT"); v != "" {
		return v, nil
	}
	if v := os.Getenv("HOOK_PATH"); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("CONTAINER_VGPU_MOUNT or HOOK_PATH not set")
}

// IsGPUSharingPod reports whether the pod requests KAI GPU sharing via
// gpu-fraction or gpu-memory annotations (replaces HAMi's hami.io/vgpu-node filter).
func IsGPUSharingPod(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if _, ok := pod.Annotations[GPUFractionAnnotation]; ok {
		return true
	}
	if _, ok := pod.Annotations[GPUMemoryAnnotation]; ok {
		return true
	}
	return false
}

// NewContainerLister builds a node-scoped lister that scans libvgpu cache dirs.
//
// Pay attention:
//   - Blocks until the pod informer syncs (needs RBAC pods get/list/watch).
//   - Empty KUBECONFIG uses in-cluster config.
//   - Call Stop() on shutdown; Stop is idempotent (sync.Once).
func NewContainerLister() (*ContainerLister, error) {
	mountPath, err := MountPath()
	if err != nil {
		return nil, err
	}
	config, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		klog.Errorf("Failed to build kubeconfig: %v", err)
		return nil, err
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Errorf("Failed to build clientset: %v", err)
		return nil, err
	}

	nodeName := os.Getenv(NodeNameEnvName)
	if nodeName == "" {
		return nil, fmt.Errorf("env %s not set", NodeNameEnvName)
	}

	lister := &ContainerLister{
		containerPath: filepath.Join(mountPath, "containers"),
		containers:    make(map[string]*ContainerUsage),
		clientset:     clientset,
		nodeName:      nodeName,
		stopCh:        make(chan struct{}),
	}

	if err := lister.initInformerWithConfig(resyncInterval); err != nil {
		lister.Stop()
		return nil, err
	}

	return lister, nil
}

// WithContainers calls fn with the cache map while holding the lister lock,
// keyed by {podUID}_{containerName}.
//
// Pay attention: ContainerUsage.Info reads mmap'd memory that Update() unmaps when
// a pod goes away, so fn must read values it needs and must not retain the map or
// any *ContainerUsage after returning. fn must not call Update() (same mutex).
func (l *ContainerLister) WithContainers(fn func(containers map[string]*ContainerUsage)) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	fn(l.containers)
}

// PodLister returns the node-scoped pod lister (spec.nodeName = NODE_NAME).
func (l *ContainerLister) PodLister() corelisters.PodLister {
	return l.podLister
}

// NodeName returns the node this lister is bound to.
func (l *ContainerLister) NodeName() string {
	return l.nodeName
}

// Stop stops the pod informer. Safe to call more than once.
func (l *ContainerLister) Stop() {
	l.stopOnce.Do(func() {
		close(l.stopCh)
	})
}

// Update rescans host cache directories, mmaps new ones, and deletes stale ones.
//
// Pay attention:
//   - Only directories named {podUID}_{containerName} are considered (HAMi-core #219).
//     Bare files at that path are skipped.
//   - The shared region is read from {dir}/usage.cache.
//   - Orphan dirs (pod UID gone) are removed after resyncInterval grace.
//   - Existing map entries are kept while their usage.cache is the file that
//     was mapped; values update via shared mmap. An entry whose directory is
//     gone is dropped, and one whose file was replaced is reloaded.
//   - Safe to call from the ticker and from Collect concurrently (mutex).
func (l *ContainerLister) Update() error {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	for name, c := range l.containers {
		if c.faulted {
			klog.Infof("Reloading cache %s after a read fault", name)
			l.dropContainer(name)
		}
	}

	entries, err := os.ReadDir(l.containerPath)
	if err != nil {
		return err
	}

	pods, err := l.podLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list pods: %v", err)
	}

	podUIDs := make(map[string]bool, len(pods))
	for _, pod := range pods {
		podUIDs[string(pod.UID)] = true
	}

	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			klog.V(4).Infof("Skipping non-directory %q; KAI expects containers/{uid}_{name}/usage.cache (HAMi-core #219)", entry.Name())
			continue
		}
		dirPath := filepath.Join(l.containerPath, entry.Name())
		podUID, containerName, ok := parseCacheDirName(entry.Name())
		if !ok {
			klog.V(4).Infof("Skipping cache dir with unexpected name %q", entry.Name())
			continue
		}
		if !podUIDs[podUID] {
			dirInfo, err := os.Stat(dirPath)
			if err == nil && dirInfo.ModTime().Add(resyncInterval).After(time.Now()) {
				continue
			}
			klog.Infof("Removing %s in monitorpath, pod %s is gone", dirPath, podUID)
			l.dropContainer(entry.Name())
			_ = os.RemoveAll(dirPath)
			continue
		}
		seen[entry.Name()] = true
		if c, ok := l.containers[entry.Name()]; ok {
			info, err := os.Lstat(filepath.Join(dirPath, usageCacheFileName))
			if err == nil && os.SameFile(c.file, info) {
				continue
			}
			klog.Infof("Reloading cache %s, usage.cache was replaced", dirPath)
			l.dropContainer(entry.Name())
		}
		usage, err := loadCacheDir(dirPath)
		if err != nil {
			klog.Errorf("Failed to load cache: %s, error: %v", dirPath, err)
			continue
		}
		if usage == nil {
			// libvgpu has not initialised the shared region yet (no cuInit in container).
			continue
		}
		usage.PodUID = podUID
		usage.ContainerName = containerName
		l.containers[entry.Name()] = usage
		klog.Infof("Adding ctr cache %s in monitorpath", dirPath)
	}
	for name := range l.containers {
		if !seen[name] {
			klog.Infof("Dropping cache %s, its directory is gone", name)
			l.dropContainer(name)
		}
	}
	return nil
}

// dropContainer unmaps and forgets one cache entry. Callers must hold l.mutex.
func (l *ContainerLister) dropContainer(name string) {
	c, ok := l.containers[name]
	if !ok {
		return
	}
	delete(l.containers, name)
	if err := syscall.Munmap(c.data); err != nil {
		klog.Errorf("Failed to munmap cache of %s: %v", name, err)
	}
}

// parseCacheDirName splits "{podUID}_{containerName}" on the first underscore.
// Container names that contain "_" are preserved (SplitN 2). Returns ok=false
// if the name has no separator or empty parts.
func parseCacheDirName(name string) (podUID, containerName string, ok bool) {
	parts := strings.SplitN(name, "_", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

const usageCacheFileName = "usage.cache"

// loadCacheDir mmaps {dirPath}/usage.cache (HAMi-core #219) and selects the v0/v1 overlay.
// Returns (nil, nil) when the file is missing or not yet initialised (normal before cuInit).
func loadCacheDir(dirPath string) (*ContainerUsage, error) {
	return loadCacheFile(filepath.Join(dirPath, usageCacheFileName))
}

// loadCacheFile mmaps one shared-region file and selects the v0/v1 overlay.
//
// Pay attention:
//   - Returns (nil, nil) while libvgpu has created the file but not yet written the
//     magic (no cuInit yet); the caller retries on a later Update.
//   - Maps the file read-only and refuses a symlink or any non-regular file: the
//     cache dir is writable by every workload, and the monitor only reads it.
//   - The size comes from the opened file, and the mapping is capped at the
//     largest region, since the workload controls the file.
//   - Size legacyV0CacheSize → v0, else majorVersion 1 → v1; the mapping must cover
//     the whole shared region before casting.
func loadCacheFile(cacheFile string) (*ContainerUsage, error) {
	// O_NONBLOCK keeps a FIFO swapped in by the workload from blocking Update.
	f, err := os.OpenFile(cacheFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if os.IsNotExist(err) {
			klog.V(4).Infof("No cache file %s yet", cacheFile)
			return nil, nil
		}
		klog.Errorf("Failed to open cache file: %s, error: %v", cacheFile, err)
		return nil, err
	}
	defer func(f *os.File) {
		_ = f.Close()
	}(f)
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat cache file %s: %w", cacheFile, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cache file %s is not a regular file", cacheFile)
	}
	if info.Size() < int64(unsafe.Sizeof(headerT{})) {
		klog.V(4).Infof("Cache file %s is %d bytes, libvgpu has not sized it yet", cacheFile, info.Size())
		return nil, nil
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, int(min(info.Size(), int64(v1.SpecSize()))), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		klog.Errorf("Failed to mmap cache file: %s, error: %v", cacheFile, err)
		return nil, err
	}
	var head headerT
	if err := readMapping(func() { head = *(*headerT)(unsafe.Pointer(&data[0])) }); err != nil {
		_ = syscall.Munmap(data)
		return nil, fmt.Errorf("read cache file %s: %w", cacheFile, err)
	}
	if head.initializedFlag != SharedRegionMagicFlag {
		_ = syscall.Munmap(data)
		klog.V(4).Infof("Cache file %s has no magic flag yet, container has not called cuInit", cacheFile)
		return nil, nil
	}

	usage := &ContainerUsage{data: data, file: info}
	switch {
	case info.Size() == legacyV0CacheSize:
		if info.Size() < int64(v0.SpecSize()) {
			return nil, truncatedCache(data, cacheFile, info.Size(), v0.SpecSize())
		}
		klog.V(3).Infof("Casting cache file %s as v0", cacheFile)
		usage.Info = v0.CastSpec(data)
	case head.majorVersion == 1:
		if info.Size() < int64(v1.SpecSize()) {
			return nil, truncatedCache(data, cacheFile, info.Size(), v1.SpecSize())
		}
		klog.V(3).Infof("Casting cache file %s as v1", cacheFile)
		usage.Info = v1.CastSpec(data)
	default:
		_ = syscall.Munmap(data)
		return nil, fmt.Errorf("unknown cache file size %d version %d.%d", info.Size(), head.majorVersion, head.minorVersion)
	}
	return usage, nil
}

// truncatedCache unmaps data and reports a shared region too short to overlay.
func truncatedCache(data []byte, cacheFile string, size int64, want int) error {
	_ = syscall.Munmap(data)
	return fmt.Errorf("cache file %s is %d bytes, shared region needs %d", cacheFile, size, want)
}

// initInformerWithConfig starts a SharedInformerFactory filtered to this node.
// Blocks until the pod cache has synced.
func (l *ContainerLister) initInformerWithConfig(resyncInterval time.Duration) error {
	l.informerFactory = informers.NewSharedInformerFactoryWithOptions(
		l.clientset,
		resyncInterval,
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.FieldSelector = fmt.Sprintf("spec.nodeName=%s", l.nodeName)
		}),
	)

	podInformer := l.informerFactory.Core().V1().Pods()
	l.podInformer = podInformer.Informer()
	l.podLister = podInformer.Lister()
	l.podListerSynced = l.podInformer.HasSynced

	if _, err := l.podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		DeleteFunc: l.onPodDelete,
	}); err != nil {
		return fmt.Errorf("failed to add pod informer event handler: %w", err)
	}

	l.informerFactory.Start(l.stopCh)

	if !cache.WaitForCacheSync(l.stopCh, l.podListerSynced) {
		return fmt.Errorf("failed to sync pod informer cache")
	}

	klog.Info("Pod informer started successfully")
	return nil
}

// onPodDelete logs pod removals. Cache-dir cleanup is handled lazily in Update()
// once the UID disappears from the lister (with resyncInterval grace).
func (l *ContainerLister) onPodDelete(obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("couldn't get object from tombstone %+v", obj)
			return
		}
		pod, ok = tombstone.Obj.(*corev1.Pod)
		if !ok {
			klog.Errorf("tombstone contained object that is not a Pod: %+v", obj)
			return
		}
	}
	klog.V(5).Infof("Pod removed: %s/%s", pod.Namespace, pod.Name)
}
