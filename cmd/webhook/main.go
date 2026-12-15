/*
Copyright The HAMi Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package main implements the mutating admission webhook for KAI resource isolator.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	defaultListen               = ":8443"
	volumeName                  = "kai-resource-isolator-vgpu"
	volumeNamePreload           = "kai-resource-isolator-preload"
	volumeNameContainers        = "kai-resource-isolator-containers"
	injectAnnotationKey         = "kai-resource-isolator.io/inject"
	gpuFractionKey              = "gpu-fraction"
	gpuMemoryKey                = "gpu-memory"
	gpuFractionContainerNameKey = "gpu-fraction-container-name" // KAI-scheduler annotation
	envPodUID                   = "POD_UID"
	envContainerName            = "CONTAINER_NAME"
	envContainerVgpuMount       = "CONTAINER_VGPU_MOUNT"
	envSharedCache              = "CUDA_DEVICE_MEMORY_SHARED_CACHE"
	preloadFileName             = "ld.so.preload"
	usageCacheFileName          = "usage.cache"
	// cacheDirExpr is the {podUID}_{containerName} directory the monitor reads.
	cacheDirExpr = "$(" + envPodUID + ")_$(" + envContainerName + ")"
	// maxBodyBytes matches the API server's 3 MiB request limit.
	maxBodyBytes = 3 << 20
	// drainDelay and shutdownTimeout together stay below the default 30s
	// termination grace period.
	drainDelay      = 5 * time.Second
	shutdownTimeout = 15 * time.Second
)

func main() {
	certFile := flag.String("tls-cert-file", "/etc/tls/tls.crt", "TLS certificate")
	keyFile := flag.String("tls-private-key-file", "/etc/tls/tls.key", "TLS private key")
	listen := flag.String("listen", defaultListen, "Listen address")
	containerMount := flag.String("container-vgpu-mount", getenv("CONTAINER_VGPU_MOUNT", "/usr/local/vgpu"), "Mount path inside the pod for the node vgpu directory (must match DaemonSet install path and ld.so.preload)")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/mutate", func(w http.ResponseWriter, r *http.Request) {
		handleMutate(w, r, *containerMount)
	})

	certs := &certReloader{certFile: *certFile, keyFile: *keyFile}
	if _, err := certs.get(nil); err != nil {
		fmt.Fprintf(os.Stderr, "load tls cert: %v\n", err)
		os.Exit(1)
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS12},
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	log.Printf("webhook starting listen=%s containerVgpuMount=%s annotationKeys=%s|%s", *listen, *containerMount, gpuFractionKey, gpuMemoryKey)

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := serve(ctx, srv, ln, drainDelay); err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}
}

// serve runs srv until ctx ends. It then keeps accepting requests for drain,
// because the API server is still routed here until the endpoint removal has
// reached every node, and finishes the open ones. With failurePolicy Ignore, a
// request lost here admits the pod without a memory limit.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, drain time.Duration) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Printf("webhook stopping, draining for %s", drain)
	select {
	case err := <-errc:
		return err
	case <-time.After(drain):
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// certReloader serves the key pair on disk and reloads it when the cert file
// changes, so a renewed Secret is picked up without a restart.
type certReloader struct {
	certFile, keyFile string
	mu                sync.Mutex
	cert              *tls.Certificate
	modTime           time.Time
}

func (r *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, err := os.Stat(r.certFile)
	if err != nil {
		if r.cert != nil {
			log.Printf("stat tls cert failed, keeping the old one: %v", err)
			return r.cert, nil
		}
		return nil, err
	}
	if r.cert != nil && st.ModTime().Equal(r.modTime) {
		return r.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if r.cert != nil {
			log.Printf("reload tls cert failed, keeping the old one: %v", err)
			return r.cert, nil
		}
		return nil, err
	}
	r.cert, r.modTime = &cert, st.ModTime()
	return r.cert, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func handleMutate(w http.ResponseWriter, r *http.Request, containerMount string) {
	if r.Method != http.MethodPost {
		log.Printf("mutate reject: method=%s", r.Method)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		log.Printf("mutate read body failed: %v", err)
		code := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			code = http.StatusRequestEntityTooLarge
		}
		http.Error(w, err.Error(), code)
		return
	}
	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil {
		log.Printf("mutate decode admission review failed: %v", err)
		http.Error(w, fmt.Sprintf("decode: %v", err), http.StatusBadRequest)
		return
	}
	if review.Request == nil {
		log.Printf("mutate reject: missing request")
		http.Error(w, "missing request", http.StatusBadRequest)
		return
	}

	resp := admissionv1.AdmissionResponse{
		UID:     review.Request.UID,
		Allowed: true,
	}

	pod := corev1.Pod{}
	if err := json.Unmarshal(review.Request.Object.Raw, &pod); err != nil {
		log.Printf("mutate uid=%s unmarshal pod failed: %v", review.Request.UID, err)
		resp.Result = &metav1.Status{
			Message: fmt.Sprintf("unmarshal pod: %v", err),
			Code:    http.StatusBadRequest,
		}
		resp.Allowed = false
		writeAdmission(w, &review, resp)
		return
	}

	// Before the opt-out: a pod owner can add the annotation to a running pod.
	if review.Request.SubResource == "ephemeralcontainers" {
		if err := checkEphemeralContainers(&pod); err != nil {
			log.Printf("mutate uid=%s ns=%s pod=%s rejected: %v", review.Request.UID, pod.Namespace, pod.Name, err)
			resp.Result = &metav1.Status{Message: err.Error(), Code: http.StatusForbidden}
			resp.Allowed = false
		}
		writeAdmission(w, &review, resp)
		return
	}

	if pod.Annotations != nil && strings.EqualFold(pod.Annotations[injectAnnotationKey], "false") {
		log.Printf("mutate uid=%s ns=%s pod=%s skipped: annotation %s=false", review.Request.UID, pod.Namespace, pod.Name, injectAnnotationKey)
		writeAdmission(w, &review, resp)
		return
	}

	patch, err := buildJSONPatch(&pod, containerMount)
	if err != nil {
		log.Printf("mutate uid=%s ns=%s pod=%s build patch failed: %v", review.Request.UID, pod.Namespace, pod.Name, err)
		resp.Result = &metav1.Status{Message: err.Error(), Code: http.StatusInternalServerError}
		resp.Allowed = false
		writeAdmission(w, &review, resp)
		return
	}
	if len(patch) == 0 {
		log.Printf("mutate uid=%s ns=%s pod=%s skipped: missing annotations %q or %q", review.Request.UID, pod.Namespace, pod.Name, gpuFractionKey, gpuMemoryKey)
		writeAdmission(w, &review, resp)
		return
	}
	log.Printf("mutate uid=%s ns=%s pod=%s injected: patchBytes=%d", review.Request.UID, pod.Namespace, pod.Name, len(patch))
	pt := admissionv1.PatchTypeJSONPatch
	resp.Patch = patch
	resp.PatchType = &pt

	writeAdmission(w, &review, resp)
}

func writeAdmission(w http.ResponseWriter, review *admissionv1.AdmissionReview, resp admissionv1.AdmissionResponse) {
	// Without the request: it carries the whole pod, which the API server has.
	out := admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: &resp}
	if out.APIVersion == "" {
		out.APIVersion = admissionv1.SchemeGroupVersion.String()
	}
	if out.Kind == "" {
		out.Kind = "AdmissionReview"
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	if err := enc.Encode(out); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func buildJSONPatch(pod *corev1.Pod, containerMount string) ([]byte, error) {
	if !podNeedsInjection(pod) {
		return nil, nil
	}

	target, specField, err := fractionContainer(pod)
	if err != nil {
		return nil, err
	}
	// v1 metrics mounts/env apply only when the fraction target is a regular container.
	metricsEnabled := specField == "containers"
	containersMountPath := path.Join(containerMount, "containers")

	// The preload is a File volume, so kubelet holds the container back until
	// libsync has installed it. A missing subPath source would be created as an
	// empty directory instead, and the container would run without a limit.
	vols := []corev1.Volume{
		hostPathVolume(volumeName, containerMount, corev1.HostPathDirectoryOrCreate),
		hostPathVolume(volumeNamePreload, path.Join(containerMount, preloadFileName), corev1.HostPathFile),
	}
	mounts := []corev1.VolumeMount{
		{Name: volumeName, MountPath: containerMount, ReadOnly: true},
		{Name: volumeNamePreload, MountPath: "/etc/" + preloadFileName, ReadOnly: true},
	}
	if metricsEnabled {
		vols = append(vols, hostPathVolume(volumeNameContainers, containersMountPath, corev1.HostPathDirectoryOrCreate))
		mounts = append(mounts,
			// Only the container's own directory: the limit is read from the
			// cache file, so the whole host directory would let a workload
			// change the limit of other pods.
			corev1.VolumeMount{Name: volumeNameContainers, MountPath: containersMountPath, SubPathExpr: cacheDirExpr},
		)
	}
	c := target.container
	if err := checkReservedNames(pod, c, vols, mounts); err != nil {
		return nil, err
	}

	var ops []map[string]interface{}

	var newVols []interface{}
	for _, v := range vols {
		if !hasVolume(pod, v) {
			newVols = append(newVols, v)
		}
	}
	if len(newVols) > 0 {
		if len(pod.Spec.Volumes) == 0 {
			ops = append(ops, map[string]interface{}{
				"op":    "add",
				"path":  "/spec/volumes",
				"value": newVols,
			})
		} else {
			for _, vol := range newVols {
				ops = append(ops, map[string]interface{}{
					"op":    "add",
					"path":  "/spec/volumes/-",
					"value": vol,
				})
			}
		}
	}

	var newMounts []interface{}
	for _, m := range mounts {
		if !hasMount(c, m) {
			newMounts = append(newMounts, m)
		}
	}
	if len(newMounts) > 0 {
		if len(c.VolumeMounts) == 0 {
			ops = append(ops, map[string]interface{}{
				"op":    "add",
				"path":  fmt.Sprintf("/spec/%s/%d/volumeMounts", specField, target.index),
				"value": newMounts,
			})
		} else {
			for _, m := range newMounts {
				ops = append(ops, map[string]interface{}{
					"op":    "add",
					"path":  fmt.Sprintf("/spec/%s/%d/volumeMounts/-", specField, target.index),
					"value": m,
				})
			}
		}
	}

	if metricsEnabled {
		ops = appendMetricsEnv(ops, specField, target.index, c, c.Name, containerMount)
	}

	if len(ops) == 0 {
		return nil, nil
	}
	return json.Marshal(ops)
}

type containerRef struct {
	container *corev1.Container
	index     int
}

// fractionContainer resolves the GPU fraction container — the only safe
// preload target — mirroring KAI-scheduler's GetFractionContainerRef:
// named by annotation (init containers first), defaulting to containers[0].
func fractionContainer(pod *corev1.Pod) (ref containerRef, specField string, err error) {
	name, found := "", false
	if pod.Annotations != nil {
		name, found = pod.Annotations[gpuFractionContainerNameKey]
	}
	if !found {
		if len(pod.Spec.Containers) == 0 {
			return containerRef{}, "", fmt.Errorf("pod has no containers")
		}
		return containerRef{container: &pod.Spec.Containers[0], index: 0}, "containers", nil
	}

	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == name {
			return containerRef{container: &pod.Spec.InitContainers[i], index: i}, "initContainers", nil
		}
	}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return containerRef{container: &pod.Spec.Containers[i], index: i}, "containers", nil
		}
	}
	return containerRef{}, "", fmt.Errorf("container with name %s not found for fraction request", name)
}

func hostPathVolume(name, hostPath string, t corev1.HostPathType) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: hostPath, Type: &t}}}
}

// checkReservedNames rejects a pod that already uses the names of the volumes
// the webhook injects, unless it is exactly what the webhook would add. Mount
// validation runs after mutation, so a container that mounts an injected
// volume by name would otherwise get the host directory, writable, and a pod
// volume of that name would replace the host directory for the preload.
func checkReservedNames(pod *corev1.Pod, target *corev1.Container, vols []corev1.Volume, mounts []corev1.VolumeMount) error {
	for _, v := range pod.Spec.Volumes {
		if isReservedName(v.Name) && !slices.ContainsFunc(vols, func(w corev1.Volume) bool { return reflect.DeepEqual(v, w) }) {
			return fmt.Errorf("volume %s is reserved for kai-resource-isolator", v.Name)
		}
	}
	check := func(c *corev1.Container) error {
		for _, m := range c.VolumeMounts {
			if isReservedName(m.Name) && (c != target || !containsMount(mounts, m)) {
				return fmt.Errorf("container %s mounts %s, which is reserved for kai-resource-isolator", c.Name, m.Name)
			}
		}
		return nil
	}
	for i := range pod.Spec.InitContainers {
		if err := check(&pod.Spec.InitContainers[i]); err != nil {
			return err
		}
	}
	for i := range pod.Spec.Containers {
		if err := check(&pod.Spec.Containers[i]); err != nil {
			return err
		}
	}
	return nil
}

// checkEphemeralContainers rejects an ephemeral container that mounts an
// injected volume. These are added to a running pod, so checkReservedNames never
// sees them, and such a mount is the writable host directory: the container
// could replace libvgpu.so for every GPU pod on the node.
func checkEphemeralContainers(pod *corev1.Pod) error {
	for _, c := range pod.Spec.EphemeralContainers {
		for _, m := range c.VolumeMounts {
			if isReservedName(m.Name) {
				return fmt.Errorf("ephemeral container %s mounts %s, which is reserved for kai-resource-isolator", c.Name, m.Name)
			}
		}
	}
	return nil
}

func isReservedName(name string) bool {
	return name == volumeName || name == volumeNamePreload || name == volumeNameContainers
}

// appendMetricsEnv sets the variables the cache directory mount is named from
// and the path of the cache file in it. The webhook owns them on the fraction
// container: other copies are removed, and setting them in env also overrides
// values the workload brings through envFrom.
func appendMetricsEnv(ops []map[string]interface{}, containerField string, index int, c *corev1.Container, containerName, containerMount string) []map[string]interface{} {
	basePath := fmt.Sprintf("/spec/%s/%d/env", containerField, index)
	want := []corev1.EnvVar{
		{Name: envPodUID, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
		{Name: envContainerName, Value: containerName},
		{Name: envContainerVgpuMount, Value: containerMount},
		{Name: envSharedCache, Value: path.Join(containerMount, "containers", usageCacheFileName)},
	}

	kept := make(map[string]bool, len(want))
	var remove []int
	for j, e := range c.Env {
		for _, w := range want {
			if e.Name != w.Name {
				continue
			}
			if !kept[w.Name] && reflect.DeepEqual(e, w) {
				kept[w.Name] = true
			} else {
				remove = append(remove, j)
			}
		}
	}
	for i := len(remove) - 1; i >= 0; i-- {
		ops = append(ops, map[string]interface{}{
			"op":   "remove",
			"path": fmt.Sprintf("%s/%d", basePath, remove[i]),
		})
	}

	var newEnvs []interface{}
	for _, w := range want {
		if !kept[w.Name] {
			newEnvs = append(newEnvs, w)
		}
	}
	if len(newEnvs) == 0 {
		return ops
	}
	if c.Env == nil {
		return append(ops, map[string]interface{}{
			"op":    "add",
			"path":  basePath,
			"value": newEnvs,
		})
	}
	for _, env := range newEnvs {
		ops = append(ops, map[string]interface{}{
			"op":    "add",
			"path":  basePath + "/-",
			"value": env,
		})
	}
	return ops
}

func podNeedsInjection(pod *corev1.Pod) bool {
	if pod.Annotations == nil {
		return false
	}
	_, hasFraction := pod.Annotations[gpuFractionKey]
	_, hasMemory := pod.Annotations[gpuMemoryKey]
	return hasFraction || hasMemory
}

func hasVolume(pod *corev1.Pod, v corev1.Volume) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(w corev1.Volume) bool { return reflect.DeepEqual(v, w) })
}

func hasMount(c *corev1.Container, m corev1.VolumeMount) bool {
	return containsMount(c.VolumeMounts, m)
}

// containsMount compares with DeepEqual: newer k8s.io/api versions add fields
// that make VolumeMount not comparable with ==.
func containsMount(mounts []corev1.VolumeMount, m corev1.VolumeMount) bool {
	return slices.ContainsFunc(mounts, func(o corev1.VolumeMount) bool { return reflect.DeepEqual(o, m) })
}
