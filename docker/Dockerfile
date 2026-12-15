# Stage 1: Build libvgpu.so
FROM nvidia/cuda:12.9.2-cudnn-devel-ubuntu20.04@sha256:b0f6d8a03bcddac00f7cb42e16d2d0d8c4eb211ae5305efe991e5f1b81164fdc AS libvgpu-builder
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends cmake make gcc g++ && rm -rf /var/lib/apt/lists/*
WORKDIR /build/libvgpu
COPY libvgpu/ ./
RUN bash ./build.sh && test -f /build/libvgpu/build/libvgpu.so

# Stage 2: Build Go binaries (webhook + monitor)
FROM golang:1.27-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS go-builder
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /webhook ./cmd/webhook
# go-nvml requires CGO for generated bindings; libnvidia-ml is dlopened at runtime.
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /monitor ./cmd/monitor

# Stage 3: Final image
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd
RUN groupadd --system nonroot && useradd --system --gid nonroot --uid 65532 --no-create-home nonroot
COPY --from=libvgpu-builder /build/libvgpu/build/libvgpu.so /artifacts/libvgpu.so
COPY --from=go-builder /webhook /webhook
COPY --from=go-builder /monitor /monitor
USER nonroot:nonroot
ENTRYPOINT ["/webhook"]
