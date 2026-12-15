# Copyright The HAMi Authors.
# SPDX-License-Identifier: Apache-2.0

CHART := chart/kai-resource-isolator

.PHONY: all
all: verify

## test: run the Go unit tests with the race detector
.PHONY: test
test:
	go test -race ./...

## lint: run golangci-lint (needs golangci-lint on PATH, e.g. ~/go/bin/golangci-lint)
.PHONY: lint
lint:
	golangci-lint run

## helm-lint: run helm lint on the chart (needs helm on PATH)
.PHONY: helm-lint
helm-lint:
	helm lint $(CHART)

## helm-template: render the chart with defaults and with the optional values enabled
## (output is discarded, this target only checks that the chart renders)
.PHONY: helm-template
helm-template:
	helm template kai-resource-isolator $(CHART) > /dev/null
	helm template kai-resource-isolator $(CHART) --set monitor.enabled=true,monitor.serviceMonitor.enabled=true,tls.certManager.enabled=true,tls.patch.enabled=false > /dev/null

## chart-test: assert the chart render invariants (webhook PodDisruptionBudget,
## empty or out of range availability values fall back to minAvailable: 1);
## needs helm on PATH
.PHONY: chart-test
chart-test:
	hack/chart-tests.sh

## verify: run the tests and the chart checks; lint is a separate target because
## it needs golangci-lint on PATH, so make verify still works without it; the CI
## test and helm jobs cover the same ground, and the Lint workflow runs
## golangci-lint
.PHONY: verify
verify: test helm-lint helm-template chart-test
