# kai-resource-isolator

> GPU memory isolation for [KAI-Scheduler](https://github.com/NVIDIA/KAI-Scheduler) GPU-sharing workloads, powered by [HAMi-core](https://github.com/Project-HAMi/HAMi-core).

`kai-resource-isolator` enforces a **GPU memory limit per container**. KAI-Scheduler lets a Pod request a share of a GPU through `gpu-fraction` or `gpu-memory` annotations (e.g. `gpu-memory: "4096"` for 4096 MiB), but without memory isolation a container can still allocate the full GPU memory at the CUDA level. This project closes that gap: it mounts [HAMi-core](https://github.com/Project-HAMi/HAMi-core)'s `libvgpu.so` into GPU-sharing Pods so that CUDA memory allocation calls are intercepted and capped at the amount the Pod was allocated.

## How it works

Two components collaborate to make GPU sharing safe:

| Component | Role |
| --- | --- |
| **DaemonSet** (`libsync`) | Copies `libvgpu.so` (HAMi-core) to `/usr/local/vgpu` on every node, or on the nodes `librarySync.nodeSelector` selects |
| **Mutating webhook** | Injects the `/usr/local/vgpu` hostPath volume and a `libvgpu.so` file mount into Pods that request GPU-sharing resources |

When a GPU-sharing Pod is submitted, the runtime flow is:

1. **KAI-Scheduler** selects a node and injects the memory-limit environment variables. On the HAMi-core fallback path that includes `CUDA_DEVICE_MEMORY_LIMIT` and `LD_PRELOAD=/usr/local/vgpu/libvgpu.so`.
2. **kai-resource-isolator webhook** injects the `hostPath` volume mount (`/usr/local/vgpu`) so `libvgpu.so` is visible at the path `LD_PRELOAD` names.
3. The container starts once `libsync` has installed `libvgpu.so` on the node; until then the Pod stays in `ContainerCreating`. `libvgpu.so` intercepts CUDA memory allocation calls and enforces the limit set by `CUDA_DEVICE_MEMORY_LIMIT`.

KAI-Scheduler loads `libvgpu.so` with `LD_PRELOAD`. See [Compatibility](#compatibility).

```mermaid
flowchart TD
    WORK["Workload requesting GPU sharing<br/>(annotations: gpu-memory / gpu-fraction)"]
    SCHED["KAI-Scheduler<br/>(Scheduler + Binder)"]
    POD["GPU-sharing Pod"]
    CNT["Container starts"]
    LIB["libvgpu.so (HAMi-core)<br/>on host: /usr/local/vgpu"]
    LIMIT(["Per-container<br/>VRAM limit"])

    subgraph iso["kai-resource-isolator"]
      DS["DaemonSet — libsync<br/>syncs libvgpu.so to GPU nodes"]
      WH["Mutating webhook<br/>injects /usr/local/vgpu"]
    end

    WORK --> SCHED
    SCHED -->|"1. selects node,<br/>sets limit env and LD_PRELOAD"| POD
    DS --> LIB
    WH -->|"2. injects /usr/local/vgpu<br/>and libvgpu.so"| POD
    POD -->|"3. container starts"| CNT
    LIB -. mounted into .-> CNT
    CNT -->|"4. intercepts CUDA alloc,<br/>enforces limit"| LIMIT

    classDef iso fill:#eef2ff,stroke:#4f46e5,color:#1e1b4b
    classDef ext fill:#f0fdf4,stroke:#16a34a,color:#14532d
    classDef goal fill:#fef3c7,stroke:#d97706,color:#451a03
    class DS,WH iso
    class SCHED ext
    class LIMIT goal
```

## Compatibility

HAMi-core isolation needs both sides of this table. kai-resource-isolator 1.1.0 loads `libvgpu.so` by mounting `/etc/ld.so.preload`. This tree, and the next release after 1.1.0, only mount the library; KAI-Scheduler must set `LD_PRELOAD`.

| kai-resource-isolator | KAI-Scheduler | HAMi-core `libvgpu.so` load | GPU memory isolation |
| --- | --- | --- | --- |
| 1.1.0 and earlier | ≥ 0.17.0, including v0.19.3 | webhook mounts `/etc/ld.so.preload` | works |
| 1.1.0 and earlier | includes [PR #2923](https://github.com/kai-scheduler/KAI-Scheduler/pull/2923) | `/etc/ld.so.preload`, plus `LD_PRELOAD` on the fallback path | works |
| after 1.1.0 (this change) | ≥ 0.17.0 without PR #2923, including released v0.19.3 | library is mounted, and KAI never sets `LD_PRELOAD` | HAMi-core path fails open |
| after 1.1.0 (this change) | includes PR #2923 | KAI sets `LD_PRELOAD=/usr/local/vgpu/libvgpu.so` when the node driver is older than 615, or the driver label is missing | works on that fallback path |

PR #2923 is on KAI-Scheduler `main`. It is **not** in the latest published KAI-Scheduler release, v0.19.3. Keep kai-resource-isolator 1.1.0 until a KAI-Scheduler release includes that PR.

Driver path after PR #2923, with this isolator change:

| Node driver label `nvidia.com/cuda.driver-version.full` | What KAI-Scheduler sets | What enforces the memory limit | `kai-vgpu-monitor` |
| --- | --- | --- | --- |
| missing, or major &lt; 615 | `CUDA_DEVICE_MEMORY_LIMIT` and `LD_PRELOAD` | HAMi-core | works, because `LD_PRELOAD` loads `libvgpu.so` |
| major ≥ 615 | `NVIDIA_GPU_MEMORY_REQUEST` and `NVIDIA_GPU_MEMORY_LIMIT` | NVIDIA cgroup limit | KAI leaves `LD_PRELOAD` unset, so the shared-memory cache stays empty |

On driver 615 and newer, memory isolation uses the NVIDIA cgroup limit. Per-container VRAM metrics still need HAMi-core loaded.

## Prerequisites

- A **KAI-Scheduler** build that includes [PR #2923](https://github.com/kai-scheduler/KAI-Scheduler/pull/2923), deployed with GPU sharing enabled (see [Quick start](#quick-start) and [Compatibility](#compatibility)).
- kai-resource-isolator 1.1.0 remains the release to use with KAI-Scheduler v0.19.3 and earlier.

## Quick start

### 1. Deploy KAI-Scheduler with GPU sharing enabled

Follow the [KAI-Scheduler GPU-sharing guide](https://github.com/kai-scheduler/KAI-Scheduler/blob/main/docs/gpu-sharing/README.md) and enable GPU sharing and the `hamicore` plugin:

```bash
helm install kai-scheduler oci://ghcr.io/kai-scheduler/kai-scheduler/kai-scheduler \
  --set global.gpuSharing=true \
  --set binder.plugins.hamicore.enabled=true \
  --namespace kai-scheduler --create-namespace \
  --version <kai-scheduler-version-with-pr-2923>
```

Use a KAI-Scheduler release that includes PR #2923. Released v0.19.3 does not; pair that release with kai-resource-isolator 1.1.0.

### 2. Deploy kai-resource-isolator

Install from the OCI registry. Published `1.1.0-chart` still mounts `/etc/ld.so.preload` and works with KAI-Scheduler v0.19.3. After this change is released, install that newer chart with a KAI-Scheduler build that includes PR #2923:

```bash
helm install kai-resource-isolator oci://docker.io/projecthami/kai-resource-isolator \
  --namespace kai-resource-isolator --create-namespace \
  --set monitor.enabled=true \
  --set monitor.serviceMonitor.enabled=true \
  --version 1.1.0-chart
```

The default `monitor.nodeSelector` is `nvidia.com/gpu.present: "true"` (NVIDIA GPU feature discovery). Set `monitor.runtimeClassName=nvidia` if NVML is only reachable through the NVIDIA runtime handler in your cluster.

The webhook adds hostPath volumes to GPU-sharing Pods, so their namespace must allow hostPath: Pod Security Admission at the `baseline` or `restricted` level rejects these Pods.

> Chart versions carry a `-chart` suffix (e.g. `1.1.0-chart`). See all available versions at [projecthami/kai-resource-isolator](https://hub.docker.com/r/projecthami/kai-resource-isolator/tags) on Docker Hub.

## What the limit does not cover

The limit applies to Pods the webhook has injected. It keeps cooperating workloads within their share and is not a security boundary against the author of a Pod: the Pod annotation `kai-resource-isolator.io/inject: "false"` and the label `kai-resource-isolator.io/webhook: ignore`, on the Pod or its namespace, both turn injection off. If tenants must not opt out, reject that annotation and label with an admission policy.

`webhook.failurePolicy` is `Ignore` by default, so a GPU-sharing Pod created while the webhook is unreachable starts without a limit. With `Fail` the API server rejects it instead, but also rejects every other new Pod in the cluster, `kube-system` included, unless the Pod or its namespace carries the `ignore` label. Before setting `Fail`, run at least two webhook replicas and label `kube-system`:

```bash
kubectl label namespace kube-system kai-resource-isolator.io/webhook=ignore
helm upgrade kai-resource-isolator oci://docker.io/projecthami/kai-resource-isolator \
  --namespace kai-resource-isolator --reuse-values \
  --set webhook.failurePolicy=Fail --set webhook.replicaCount=2 \
  --version 1.1.0-chart
```

## Per-container VRAM metrics

`kai-vgpu-monitor` is a DaemonSet that reads the shared-memory cache `libvgpu.so` writes for each GPU container and exposes HAMi-compatible gauges: `hami_vgpu_memory_used_bytes`, `hami_vgpu_memory_limit_bytes`, `hami_container_device_utilization_ratio`, and more.

```bash
curl <monitor-pod-ip>:9394/metrics
```

## Customization

Tune these Helm values for your environment:

| Value | Default | Purpose |
| --- | --- | --- |
| `commonLabels` | `{}` | Labels added to every chart-managed resource and to pod templates (not selectors) |
| `paths.containerVgpuMount` | `/usr/local/vgpu` | Mount path inside Pods; must match the DaemonSet install path and KAI-Scheduler `LD_PRELOAD` |
| `webhook.failurePolicy` | `Ignore` | `Fail` rejects Pods while the webhook is unreachable, see [above](#what-the-limit-does-not-cover) |
| `monitor.nodeSelector` | `nvidia.com/gpu.present: "true"` | Restricts the monitor DaemonSet to GPU nodes |
| `monitor.runtimeClassName` | `""` | Set to `nvidia` if NVML needs the NVIDIA runtime handler |

See [`chart/kai-resource-isolator/values.yaml`](chart/kai-resource-isolator/values.yaml) for the full set.

## Build

The build context must be the **`kai-resource-isolator` repository root** (the directory containing `go.mod`, `libvgpu/`, and `cmd/`).

```bash
git submodule update --init --recursive
docker build -f docker/Dockerfile -t <registry>/<project>/kai-resource-isolator:<tag> .
```

## Contributing

Issues and pull requests are welcome against the [Project-HAMi](https://github.com/Project-HAMi) organization. See the [`OWNERS`](OWNERS) file for maintainers.

## License

Licensed under the **Apache License 2.0**. See [`LICENSE`](LICENSE).
