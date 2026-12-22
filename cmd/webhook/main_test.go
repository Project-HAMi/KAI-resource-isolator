/*
Copyright The HAMi Authors.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	testMountPath = "/usr/local/vgpu"
	testCacheFile = testMountPath + "/containers/usage.cache"
)

type patchOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

func decodePatch(t *testing.T, raw []byte) []patchOp {
	t.Helper()
	var ops []patchOp
	if err := json.Unmarshal(raw, &ops); err != nil {
		t.Fatalf("failed to decode patch: %v", err)
	}
	return ops
}

func opsForPath(ops []patchOp, path string) []patchOp {
	var out []patchOp
	for _, op := range ops {
		if op.Path == path {
			out = append(out, op)
		}
	}
	return out
}

func makePod(annotations map[string]string, containers, initContainers []corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-pod",
			Namespace:   "test-ns",
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			Containers:     containers,
			InitContainers: initContainers,
		},
	}
}

func TestPodNeedsInjection(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{"nil annotations", nil, false},
		{"empty annotations", map[string]string{}, false},
		{"gpu-fraction", map[string]string{gpuFractionKey: "0.5"}, true},
		{"gpu-memory", map[string]string{gpuMemoryKey: "4096"}, true},
		{"both", map[string]string{gpuFractionKey: "0.5", gpuMemoryKey: "4096"}, true},
		{"unrelated annotation", map[string]string{"foo": "bar"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := makePod(tt.annotations, []corev1.Container{{Name: "main"}}, nil)
			if got := podNeedsInjection(pod); got != tt.want {
				t.Errorf("podNeedsInjection() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasMount(t *testing.T) {
	c := &corev1.Container{
		Name: "main",
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeName, MountPath: testMountPath, ReadOnly: true},
			{Name: volumeNameLib, MountPath: testMountPath + "/libvgpu.so", ReadOnly: true},
			{Name: "other", MountPath: "/data"},
		},
	}
	tests := []struct {
		name  string
		mount corev1.VolumeMount
		want  bool
	}{
		{"dir mount present", corev1.VolumeMount{Name: volumeName, MountPath: testMountPath, ReadOnly: true}, true},
		{"lib mount present", corev1.VolumeMount{Name: volumeNameLib, MountPath: testMountPath + "/libvgpu.so", ReadOnly: true}, true},
		{"writable instead of read-only", corev1.VolumeMount{Name: volumeName, MountPath: testMountPath}, false},
		{"lib path mismatch", corev1.VolumeMount{Name: volumeNameLib, MountPath: testMountPath, ReadOnly: true}, false},
		{"volume name mismatch", corev1.VolumeMount{Name: "other", MountPath: testMountPath, ReadOnly: true}, false},
		{"path mismatch", corev1.VolumeMount{Name: volumeName, MountPath: "/somewhere/else", ReadOnly: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasMount(c, tt.mount); got != tt.want {
				t.Errorf("hasMount(%+v) = %v, want %v", tt.mount, got, tt.want)
			}
		})
	}
}

func TestBuildJSONPatch_NoAnnotations(t *testing.T) {
	pod := makePod(nil, []corev1.Container{{Name: "main"}}, nil)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	if patch != nil {
		t.Errorf("expected nil patch for pod without gpu annotations, got %s", patch)
	}
}

func TestBuildJSONPatch_SingleContainer(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{{Name: "main"}},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	ops := decodePatch(t, patch)

	volOps := opsForPath(ops, "/spec/volumes")
	if len(volOps) != 1 {
		t.Fatalf("expected 1 volume op, got %d", len(volOps))
	}
	var vols []corev1.Volume
	if err := json.Unmarshal(volOps[0].Value, &vols); err != nil {
		t.Fatalf("failed to decode volumes value: %v", err)
	}
	if len(vols) != 3 {
		t.Errorf("expected 3 volumes (vgpu + lib + containers), got %d", len(vols))
	}

	mountOps := opsForPath(ops, "/spec/containers/0/volumeMounts")
	if len(mountOps) != 1 {
		t.Fatalf("expected 1 combined mount op on container 0, got %d", len(mountOps))
	}
	var mounts []corev1.VolumeMount
	if err := json.Unmarshal(mountOps[0].Value, &mounts); err != nil {
		t.Fatalf("failed to decode mounts value: %v", err)
	}
	if len(mounts) != 3 {
		t.Errorf("expected 3 mounts (dir + lib + containers), got %d", len(mounts))
	}

	envOps := opsForPath(ops, "/spec/containers/0/env")
	if len(envOps) != 1 {
		t.Fatalf("expected 1 combined env op, got %d", len(envOps))
	}
	var envs []corev1.EnvVar
	if err := json.Unmarshal(envOps[0].Value, &envs); err != nil {
		t.Fatalf("failed to decode env value: %v", err)
	}
	if len(envs) != 4 {
		t.Errorf("expected 4 metrics env vars, got %d", len(envs))
	}
	if len(ops) != 3 {
		t.Errorf("expected 3 ops total (volumes, mounts, env), got %d: %s", len(ops), patch)
	}
}

// Loading libvgpu.so is fatal in containers without GPU driver libraries,
// so only the fraction container may receive the mounts.
func TestBuildJSONPatch_MultiContainer_OnlyFractionContainer(t *testing.T) {
	pod := makePod(
		map[string]string{
			gpuFractionKey:                "0.5",
			"gpu-fraction-container-name": "gpu-container",
		},
		[]corev1.Container{
			{Name: "sidecar-a"},
			{Name: "gpu-container"},
			{Name: "sidecar-b"},
		},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	ops := decodePatch(t, patch)

	mountOps := opsForPath(ops, "/spec/containers/1/volumeMounts")
	if len(mountOps) != 1 {
		t.Fatalf("fraction container (index 1): expected 1 combined mount op, got %d", len(mountOps))
	}
	var mounts []corev1.VolumeMount
	if err := json.Unmarshal(mountOps[0].Value, &mounts); err != nil {
		t.Fatalf("failed to decode mounts value: %v", err)
	}
	if len(mounts) != 3 {
		t.Errorf("fraction container (index 1): expected 3 mounts, got %d", len(mounts))
	}
	if strings.Contains(string(patch), "ld.so.preload") {
		t.Errorf("fraction container patch must not inject ld.so.preload: %s", patch)
	}
	envOps := opsForPath(ops, "/spec/containers/1/env")
	if len(envOps) != 1 {
		t.Fatalf("fraction container: expected 1 env op, got %d", len(envOps))
	}
	for _, i := range []int{0, 2} {
		path := fmt.Sprintf("/spec/containers/%d/volumeMounts", i)
		if mountOps := opsForPath(ops, path); len(mountOps) != 0 {
			t.Errorf("non-fraction container %d: expected 0 mount ops, got %d", i, len(mountOps))
		}
		envPath := fmt.Sprintf("/spec/containers/%d/env", i)
		if envOps := opsForPath(ops, envPath); len(envOps) != 0 {
			t.Errorf("non-fraction container %d: expected 0 env ops, got %d", i, len(envOps))
		}
	}
}

func TestBuildJSONPatch_NoContainerNameAnnotation_DefaultsToFirstContainer(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{
			{Name: "main"},
			{Name: "sidecar"},
		},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	ops := decodePatch(t, patch)

	mountOps := opsForPath(ops, "/spec/containers/0/volumeMounts")
	if len(mountOps) != 1 {
		t.Fatalf("containers[0]: expected 1 combined mount op, got %d", len(mountOps))
	}
	var mounts []corev1.VolumeMount
	if err := json.Unmarshal(mountOps[0].Value, &mounts); err != nil {
		t.Fatalf("failed to decode mounts value: %v", err)
	}
	if len(mounts) != 3 {
		t.Errorf("containers[0]: expected 3 mounts, got %d", len(mounts))
	}
	if mountOps := opsForPath(ops, "/spec/containers/1/volumeMounts"); len(mountOps) != 0 {
		t.Errorf("containers[1]: expected 0 mount ops, got %d", len(mountOps))
	}
	if envOps := opsForPath(ops, "/spec/containers/1/env"); len(envOps) != 0 {
		t.Errorf("containers[1]: expected 0 env ops, got %d", len(envOps))
	}
}

func TestBuildJSONPatch_InitContainers_NotInjected(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{{Name: "main"}},
		[]corev1.Container{{Name: "setup"}},
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	ops := decodePatch(t, patch)

	if initOps := opsForPath(ops, "/spec/initContainers/0/volumeMounts"); len(initOps) != 0 {
		t.Errorf("init container: expected 0 mount ops, got %d", len(initOps))
	}
	mainOps := opsForPath(ops, "/spec/containers/0/volumeMounts")
	if len(mainOps) != 1 {
		t.Fatalf("expected 1 combined mount op on container 0, got %d", len(mainOps))
	}
	var mounts []corev1.VolumeMount
	if err := json.Unmarshal(mainOps[0].Value, &mounts); err != nil {
		t.Fatalf("failed to decode mounts value: %v", err)
	}
	if len(mounts) != 3 {
		t.Errorf("expected 3 mounts in combined op on container 0, got %d", len(mounts))
	}
}

func TestBuildJSONPatch_AnnotationNamesInitContainer(t *testing.T) {
	pod := makePod(
		map[string]string{
			gpuFractionKey:                "0.5",
			"gpu-fraction-container-name": "gpu-init",
		},
		[]corev1.Container{{Name: "main"}},
		[]corev1.Container{{Name: "gpu-init"}},
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	ops := decodePatch(t, patch)

	// Init fraction target gets the library mounts only; no metrics volumes/env in v1.
	volOps := opsForPath(ops, "/spec/volumes")
	if len(volOps) != 1 {
		t.Fatalf("expected 1 volume op, got %d", len(volOps))
	}
	var vols []corev1.Volume
	if err := json.Unmarshal(volOps[0].Value, &vols); err != nil {
		t.Fatalf("failed to decode volumes value: %v", err)
	}
	if len(vols) != 2 || vols[0].Name != volumeName || vols[1].Name != volumeNameLib {
		t.Errorf("init fraction target: expected only vgpu and lib volumes, got %+v", vols)
	}

	initOps := opsForPath(ops, "/spec/initContainers/0/volumeMounts")
	if len(initOps) != 1 {
		t.Fatalf("named init container: expected 1 combined mount op, got %d", len(initOps))
	}
	var mounts []corev1.VolumeMount
	if err := json.Unmarshal(initOps[0].Value, &mounts); err != nil {
		t.Fatalf("failed to decode mounts value: %v", err)
	}
	if len(mounts) != 2 {
		t.Errorf("named init container: expected 2 library mounts, got %d", len(mounts))
	}
	if envOps := opsForPath(ops, "/spec/initContainers/0/env"); len(envOps) != 0 {
		t.Errorf("init container: expected 0 metrics env ops, got %d", len(envOps))
	}
	if mainOps := opsForPath(ops, "/spec/containers/0/volumeMounts"); len(mainOps) != 0 {
		t.Errorf("regular container: expected 0 mount ops, got %d", len(mainOps))
	}
	s := string(patch)
	if strings.Contains(s, volumeNameContainers) || strings.Contains(s, envPodUID) {
		t.Fatalf("init fraction target should not get metrics mounts/env: %s", s)
	}
}

func TestBuildJSONPatch_AnnotationNamesUnknownContainer(t *testing.T) {
	pod := makePod(
		map[string]string{
			gpuFractionKey:                "0.5",
			"gpu-fraction-container-name": "no-such-container",
		},
		[]corev1.Container{{Name: "main"}},
		nil,
	)
	if _, err := buildJSONPatch(pod, testMountPath); err == nil {
		t.Error("expected error for unknown fraction container name, got nil")
	}
}

// A pod must not bring its own volume or mount under an injected name: its
// volume would replace the host directory the library is read from, and a mount
// of an injected volume elsewhere would give that container the host directory,
// writable, because mount validation runs after mutation.
func TestBuildJSONPatch_RejectsReservedNames(t *testing.T) {
	annotations := map[string]string{gpuFractionKey: "0.5"}
	tests := []struct {
		name string
		pod  *corev1.Pod
	}{
		{"own volume under the vgpu name", func() *corev1.Pod {
			p := makePod(annotations, []corev1.Container{{Name: "main"}}, nil)
			p.Spec.Volumes = []corev1.Volume{{Name: volumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			return p
		}()},
		{"own volume under the lib name", func() *corev1.Pod {
			p := makePod(annotations, []corev1.Container{{Name: "main"}}, nil)
			p.Spec.Volumes = []corev1.Volume{{Name: volumeNameLib, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			return p
		}()},
		{"own volume under the containers name", func() *corev1.Pod {
			p := makePod(annotations, []corev1.Container{{Name: "main"}}, nil)
			p.Spec.Volumes = []corev1.Volume{{Name: volumeNameContainers, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			return p
		}()},
		{"sidecar mounts the vgpu volume writable", makePod(annotations, []corev1.Container{
			{Name: "main"},
			{Name: "sidecar", VolumeMounts: []corev1.VolumeMount{{Name: volumeName, MountPath: "/host"}}},
		}, nil)},
		{"init container mounts the containers volume", makePod(annotations, []corev1.Container{{Name: "main"}},
			[]corev1.Container{{Name: "init", VolumeMounts: []corev1.VolumeMount{{Name: volumeNameContainers, MountPath: "/all"}}}})},
		{"fraction container mounts the whole containers dir", makePod(annotations, []corev1.Container{
			{Name: "main", VolumeMounts: []corev1.VolumeMount{{Name: volumeNameContainers, MountPath: testMountPath + "/containers"}}},
		}, nil)},
		{"fraction container mounts the vgpu dir writable", makePod(annotations, []corev1.Container{
			{Name: "main", VolumeMounts: []corev1.VolumeMount{{Name: volumeName, MountPath: testMountPath}}},
		}, nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patch, err := buildJSONPatch(tt.pod, testMountPath)
			if err == nil || !strings.Contains(err.Error(), "reserved") {
				t.Fatalf("buildJSONPatch() = %s, %v; want a reserved name error", patch, err)
			}
		})
	}
}

func TestBuildJSONPatch_MountsAlreadyPresent(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{{
			Name: "main",
			Env: []corev1.EnvVar{
				{Name: envPodUID, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
				{Name: envContainerName, Value: "main"},
				{Name: envContainerVgpuMount, Value: testMountPath},
				{Name: envSharedCache, Value: testCacheFile},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: volumeName, MountPath: testMountPath, ReadOnly: true},
				{Name: volumeNameLib, MountPath: testMountPath + "/libvgpu.so", ReadOnly: true},
				{Name: volumeNameContainers, MountPath: testMountPath + "/containers", SubPathExpr: "$(POD_UID)_$(CONTAINER_NAME)"},
			},
		}},
		nil,
	)
	pod.Spec.Volumes = []corev1.Volume{
		hostPathVolume(volumeName, testMountPath, corev1.HostPathDirectoryOrCreate),
		hostPathVolume(volumeNameLib, testMountPath+"/libvgpu.so", corev1.HostPathFile),
		hostPathVolume(volumeNameContainers, testMountPath+"/containers", corev1.HostPathDirectoryOrCreate),
	}

	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	if patch != nil {
		t.Errorf("expected nil patch when everything already present, got %s", patch)
	}
}

// applyPatch returns the pod as the API server stores it after the patch.
func applyPatch(t *testing.T, pod *corev1.Pod, patch []byte) *corev1.Pod {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	p, err := jsonpatch.DecodePatch(patch)
	if err != nil {
		t.Fatalf("decode patch: %v", err)
	}
	out, err := p.Apply(raw)
	if err != nil {
		t.Fatalf("apply patch: %v", err)
	}
	var patched corev1.Pod
	if err := json.Unmarshal(out, &patched); err != nil {
		t.Fatal(err)
	}
	return &patched
}

// A workload must not choose the variables libvgpu builds its shared-region
// path from: with another pod's UID it would attach to that pod's region.
func TestBuildJSONPatch_OverridesCachePathEnv(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{{
			Name: "main",
			Env: []corev1.EnvVar{
				{Name: "KEEP", Value: "1"},
				{Name: envPodUID, Value: "victim-uid"},
				{Name: envSharedCache, Value: "/usr/local/vgpu/containers/victim-uid_main/usage.cache"},
				{Name: envContainerName, Value: "victim"},
				{Name: envContainerVgpuMount, Value: "/tmp/elsewhere"},
				{Name: envPodUID, Value: "victim-uid"},
			},
		}},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	got := map[string][]corev1.EnvVar{}
	for _, e := range applyPatch(t, pod, patch).Spec.Containers[0].Env {
		got[e.Name] = append(got[e.Name], e)
	}
	if len(got["KEEP"]) != 1 {
		t.Errorf("unrelated env must stay: %+v", got)
	}
	if c := got[envSharedCache]; len(c) != 1 || c[0].Value != testCacheFile {
		t.Errorf("%s = %+v, want %s", envSharedCache, c, testCacheFile)
	}
	uid := got[envPodUID]
	if len(uid) != 1 || uid[0].ValueFrom == nil || uid[0].ValueFrom.FieldRef.FieldPath != "metadata.uid" {
		t.Errorf("%s = %+v, want one fieldRef to metadata.uid", envPodUID, uid)
	}
	if n := got[envContainerName]; len(n) != 1 || n[0].Value != "main" {
		t.Errorf("%s = %+v, want main", envContainerName, n)
	}
	if m := got[envContainerVgpuMount]; len(m) != 1 || m[0].Value != testMountPath {
		t.Errorf("%s = %+v, want %s", envContainerVgpuMount, m, testMountPath)
	}
}

func TestBuildJSONPatch_PartialMountsPresent(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{{
			Name: "main",
			VolumeMounts: []corev1.VolumeMount{
				{Name: volumeName, MountPath: testMountPath, ReadOnly: true},
			},
		}},
		nil,
	)
	pod.Spec.Volumes = []corev1.Volume{
		hostPathVolume(volumeName, testMountPath, corev1.HostPathDirectoryOrCreate),
		hostPathVolume(volumeNameLib, testMountPath+"/libvgpu.so", corev1.HostPathFile),
		hostPathVolume(volumeNameContainers, testMountPath+"/containers", corev1.HostPathDirectoryOrCreate),
	}

	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	ops := decodePatch(t, patch)

	mountOps := opsForPath(ops, "/spec/containers/0/volumeMounts/-")
	if len(mountOps) != 2 {
		t.Fatalf("expected 2 mount ops (lib + containers), got %d", len(mountOps))
	}
	var mount corev1.VolumeMount
	if err := json.Unmarshal(mountOps[0].Value, &mount); err != nil {
		t.Fatalf("failed to decode mount value: %v", err)
	}
	if mount.MountPath != testMountPath+"/libvgpu.so" || mount.Name != volumeNameLib {
		t.Errorf("expected lib mount first, got %+v", mount)
	}
}

func TestBuildJSONPatch_GpuMemoryAnnotation(t *testing.T) {
	pod := makePod(
		map[string]string{gpuMemoryKey: "4096"},
		[]corev1.Container{{Name: "main"}},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	if patch == nil {
		t.Fatal("expected patch for gpu-memory annotated pod, got nil")
	}
	s := string(patch)
	assertContains(t, s, envPodUID)
	assertContains(t, s, volumeNameContainers)
	assertContains(t, s, envSharedCache)
}

func TestBuildJSONPatch_MountValues(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{{Name: "main"}},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	ops := decodePatch(t, patch)

	volOps := opsForPath(ops, "/spec/volumes")
	if len(volOps) != 1 {
		t.Fatalf("expected 1 volume op, got %d", len(volOps))
	}
	var vols []corev1.Volume
	if err := json.Unmarshal(volOps[0].Value, &vols); err != nil {
		t.Fatalf("failed to decode volumes value: %v", err)
	}
	if len(vols) != 3 {
		t.Fatalf("expected 3 volumes in combined op, got %d", len(vols))
	}
	vol := vols[0]
	if vol.Name != volumeName {
		t.Errorf("volume name = %q, want %q", vol.Name, volumeName)
	}
	if vol.HostPath == nil || vol.HostPath.Path != testMountPath {
		t.Errorf("volume hostPath = %+v, want path %q", vol.HostPath, testMountPath)
	}
	if vol.HostPath.Type == nil || *vol.HostPath.Type != corev1.HostPathDirectoryOrCreate {
		t.Errorf("volume hostPath type = %v, want DirectoryOrCreate", vol.HostPath.Type)
	}
	// Only type File makes kubelet wait for libsync.
	if p := vols[1]; p.Name != volumeNameLib || p.HostPath == nil || p.HostPath.Path != testMountPath+"/libvgpu.so" ||
		p.HostPath.Type == nil || *p.HostPath.Type != corev1.HostPathFile {
		t.Errorf("lib volume = %+v, want hostPath type File", p)
	}
	if vols[2].Name != volumeNameContainers || vols[2].HostPath == nil || vols[2].HostPath.Path != testMountPath+"/containers" {
		t.Errorf("containers volume = %+v", vols[2])
	}

	mountOps := opsForPath(ops, "/spec/containers/0/volumeMounts")
	if len(mountOps) != 1 {
		t.Fatalf("expected 1 combined mount op, got %d", len(mountOps))
	}
	var mounts []corev1.VolumeMount
	if err := json.Unmarshal(mountOps[0].Value, &mounts); err != nil {
		t.Fatalf("failed to decode mounts value: %v", err)
	}
	if len(mounts) != 3 {
		t.Fatalf("expected 3 mounts in combined op, got %d", len(mounts))
	}
	dir, lib, containers := mounts[0], mounts[1], mounts[2]
	if dir.MountPath != testMountPath || !dir.ReadOnly {
		t.Errorf("dir mount = %+v, want mountPath %q readOnly=true", dir, testMountPath)
	}
	if lib.Name != volumeNameLib || lib.MountPath != testMountPath+"/libvgpu.so" || lib.SubPath != "" || !lib.ReadOnly {
		t.Errorf("lib mount = %+v, want %s/libvgpu.so without subPath, readOnly=true", lib, testMountPath)
	}
	if containers.MountPath != testMountPath+"/containers" || containers.SubPathExpr != "$(POD_UID)_$(CONTAINER_NAME)" || containers.ReadOnly {
		t.Errorf("containers mount = %+v, want only the container's own directory", containers)
	}

	envOps := opsForPath(ops, "/spec/containers/0/env")
	if len(envOps) != 1 {
		t.Fatalf("expected 1 env op, got %d", len(envOps))
	}
	var envs []corev1.EnvVar
	if err := json.Unmarshal(envOps[0].Value, &envs); err != nil {
		t.Fatalf("failed to decode env value: %v", err)
	}
	if len(envs) != 4 {
		t.Fatalf("expected 4 env vars, got %d", len(envs))
	}
	if envs[0].Name != envPodUID || envs[0].ValueFrom == nil || envs[0].ValueFrom.FieldRef == nil || envs[0].ValueFrom.FieldRef.FieldPath != "metadata.uid" {
		t.Errorf("POD_UID env = %+v", envs[0])
	}
	if envs[1].Name != envContainerName || envs[1].Value != "main" {
		t.Errorf("CONTAINER_NAME env = %+v", envs[1])
	}
	if envs[2].Name != envContainerVgpuMount || envs[2].Value != testMountPath {
		t.Errorf("CONTAINER_VGPU_MOUNT env = %+v", envs[2])
	}
	if envs[3].Name != envSharedCache || envs[3].Value != testCacheFile {
		t.Errorf("CUDA_DEVICE_MEMORY_SHARED_CACHE env = %+v", envs[3])
	}

	patched := applyPatch(t, pod, patch)
	for _, m := range patched.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/etc/ld.so.preload" {
			t.Errorf("patched pod still mounts /etc/ld.so.preload: %+v", m)
		}
	}
	if strings.Contains(string(patch), "ld.so.preload") {
		t.Errorf("patch must not mention ld.so.preload: %s", patch)
	}
}

func TestBuildJSONPatch_DoesNotInjectLdSoPreload(t *testing.T) {
	pod := makePod(
		map[string]string{gpuFractionKey: "0.5"},
		[]corev1.Container{{Name: "main"}},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	if patch == nil {
		t.Fatal("expected patch for gpu-fraction annotated pod, got nil")
	}
	if strings.Contains(string(patch), "ld.so.preload") || strings.Contains(string(patch), "kai-resource-isolator-preload") {
		t.Fatalf("patch still injects ld.so.preload: %s", patch)
	}
	got := applyPatch(t, pod, patch)
	for _, v := range got.Spec.Volumes {
		if v.HostPath != nil && strings.Contains(v.HostPath.Path, "ld.so.preload") {
			t.Errorf("volume %s still points at ld.so.preload: %+v", v.Name, v.HostPath)
		}
	}
	for _, m := range got.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/etc/ld.so.preload" {
			t.Errorf("container still mounts /etc/ld.so.preload: %+v", m)
		}
	}
}

func TestBuildJSONPatch_NamedRegularContainerGetsMetrics(t *testing.T) {
	pod := makePod(
		map[string]string{
			gpuFractionKey:              "0.5",
			gpuFractionContainerNameKey: "gpu-workload",
		},
		[]corev1.Container{
			{Name: "sidecar"},
			{Name: "gpu-workload"},
		},
		nil,
	)
	patch, err := buildJSONPatch(pod, testMountPath)
	if err != nil {
		t.Fatalf("buildJSONPatch() error = %v", err)
	}
	assertContains(t, string(patch), `"value":"gpu-workload"`)
	ops := decodePatch(t, patch)
	if len(opsForPath(ops, "/spec/containers/1/env")) != 1 {
		t.Fatal("expected env patch on container index 1")
	}
	if len(opsForPath(ops, "/spec/containers/0/env")) != 0 {
		t.Fatal("sidecar should not get metrics env")
	}
}

func assertContains(t *testing.T, s, substr string) {
	t.Helper()
	if !strings.Contains(s, substr) {
		t.Fatalf("patch missing %q:\n%s", substr, s)
	}
}

func TestHandleMutate_RejectsOversizedBody(t *testing.T) {
	review := []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u","object":{"metadata":{"name":"p"}}}}`)
	body := append(review, bytes.Repeat([]byte(" "), maxBodyBytes)...)
	rec := httptest.NewRecorder()
	handleMutate(rec, httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body)), testMountPath)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}

	rec = httptest.NewRecorder()
	handleMutate(rec, httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(review)), testMountPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d for a normal review, want 200", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, `"request"`) || !strings.Contains(body, `"uid":"u"`) {
		t.Errorf("response must carry the uid and not the request: %s", body)
	}
}

func TestHandleMutate_EphemeralContainers(t *testing.T) {
	for name, tc := range map[string]struct {
		mount   string
		allowed bool
	}{
		"library dir": {volumeName, false},
		"library":     {volumeNameLib, false},
		"caches":      {volumeNameContainers, false},
		"own volume":  {"data", true},
	} {
		t.Run(name, func(t *testing.T) {
			// The opt-out can be set on a running pod, so it must not matter.
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{gpuMemoryKey: "1024", injectAnnotationKey: "false"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main"}},
					EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
						Name: "debug", VolumeMounts: []corev1.VolumeMount{{Name: tc.mount, MountPath: "/x"}},
					}}},
				},
			}
			raw, err := json.Marshal(pod)
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
				UID: "u", SubResource: "ephemeralcontainers", Object: runtime.RawExtension{Raw: raw},
			}})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			handleMutate(rec, httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body)), testMountPath)
			var got admissionv1.AdmissionReview
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Response.Allowed != tc.allowed || got.Response.Patch != nil {
				t.Errorf("allowed = %v with patch %q, want %v without a patch", got.Response.Allowed, got.Response.Patch, tc.allowed)
			}
		})
	}
}
