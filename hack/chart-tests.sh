#!/usr/bin/env bash
# Copyright The HAMi Authors.
# SPDX-License-Identifier: Apache-2.0
#
# Chart render invariants for the webhook PodDisruptionBudget.
#
# What this protects against: the chart renders a PodDisruptionBudget when
# webhook.replicaCount > 1. When the availability value is read straight from
# .Values.webhook.podDisruptionBudget, a null, empty, negative or out of range
# value either fails the render or produces a spec the API server rejects. The
# worst case renders a PodDisruptionBudget with an EMPTY availability field:
# the API server silently ACCEPTS that object, so a budget that constrains
# nothing is stored as if it were a working budget. Neither failure mode is
# visible to `helm lint` or to `kubectl apply --server-side --dry-run=server`,
# because both accept an empty availability field, which is why this render
# level test is needed.
#
# Run them against another chart with
# CHART_DIR=/path/to/chart/kai-resource-isolator hack/chart-tests.sh.

set -eu

CHART_DIR="${CHART_DIR:-chart/kai-resource-isolator}"
RELEASE="kai-resource-isolator"

pass_count=0
fail_count=0
workdir="$(mktemp -d)"
trap 'chmod -R u+rwx "$workdir" 2>/dev/null; rm -rf "$workdir"' EXIT
rendered="$workdir/rendered.yaml"

pass() {
	pass_count=$((pass_count + 1))
	printf 'PASS: %s\n' "$1"
}

fail() {
	fail_count=$((fail_count + 1))
	printf 'FAIL: %s\n' "$1"
	if [ "$#" -gt 1 ]; then
		shift
		printf '      %s\n' "$@"
	fi
}

# render <extra helm template args...>; leaves the output in $rendered and the
# exit status of helm in $render_status.
render() {
	set +e
	helm template "$RELEASE" "$CHART_DIR" "$@" >"$rendered" 2>"$workdir/stderr"
	render_status=$?
	set -e
}

# pdb_count prints how many PodDisruptionBudget documents were rendered.
pdb_count() {
	awk '
		/^---[[:space:]]*$/ { in_pdb = 0; next }
		/^kind:[[:space:]]*PodDisruptionBudget[[:space:]]*$/ { in_pdb = 1; found++ }
		END { print found + 0 }
	' "$rendered"
}

# availability prints "minAvailable <value>" or "maxUnavailable <value>" for
# every availability field of the rendered PodDisruptionBudget, one per line.
# The value is normalised first, so a value that is valid but not lexically
# bare is judged on the scalar the API server sees: a trailing YAML comment is
# cut, and surrounding quotes are stripped only from a percentage. A quoted
# integer is kept quoted, because the API server stores it as a string and
# rejects any string availability value that is not a percentage.
availability() {
	awk '
		BEGIN { sq = sprintf("%c", 39) }
		/^---[[:space:]]*$/ { in_pdb = 0; next }
		/^kind:[[:space:]]*PodDisruptionBudget[[:space:]]*$/ { in_pdb = 1; next }
		in_pdb && /^[[:space:]]+(minAvailable|maxUnavailable):/ {
			line = $0
			sub(/^[[:space:]]+/, "", line)
			sub(/:[[:space:]]*/, ": ", line)
			sub(/[[:space:]]+#.*$/, "", line)
			key = line
			sub(/:.*$/, "", key)
			value = line
			sub(/^[^:]*:[[:space:]]*/, "", value)
			first = substr(value, 1, 1)
			last = substr(value, length(value), 1)
			if (length(value) >= 2 && (first == "\"" || first == sq) && first == last) {
				inner = substr(value, 2, length(value) - 2)
				if (inner ~ /%$/) {
					value = inner
				}
			}
			print key ": " value
		}
	' "$rendered"
}

# valid_availability accepts a non-negative int32 or a percentage in [0, 100].
valid_availability() {
	[ -n "$1" ] || return 1
	case "$1" in
	*%)
		number="${1%%%}"
		case "$number" in
		'' | *[!0-9]*) return 1 ;;
		esac
		[ "$number" -le 100 ] || return 1
		;;
	*)
		case "$1" in
		'' | *[!0-9]*) return 1 ;;
		esac
		# Kubernetes stores the integer arm of IntOrString in an int32.
		digits="$1"
		while [ "${digits#0}" != "$digits" ]; do digits="${digits#0}"; done
		digits="${digits:-0}"
		[ "${#digits}" -le 10 ] && [ "$digits" -le 2147483647 ] || return 1
		;;
	esac
	return 0
}

# render_error prints a one line reason why the last render or check failed.
render_error() {
	if [ "$render_status" -ne 0 ]; then
		sed -e 's/^/      /' "$workdir/stderr" | head -n 5
	fi
}

# check_no_pdb asserts the chart defaults render no PodDisruptionBudget.
check_no_pdb() {
	name="defaults render no PodDisruptionBudget (replicaCount 1)"
	render
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	count="$(pdb_count)"
	if [ "$count" -eq 0 ]; then
		pass "$name"
	else
		fail "$name" "rendered $count PodDisruptionBudget documents, expected 0"
	fi
}

# check_single_pdb_default asserts replicaCount=2 renders exactly one
# PodDisruptionBudget with minAvailable: 1.
check_single_pdb_default() {
	name="replicaCount=2 renders one PodDisruptionBudget with minAvailable 1"
	render --set webhook.replicaCount=2
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	count="$(pdb_count)"
	if [ "$count" -ne 1 ]; then
		fail "$name" "rendered $count PodDisruptionBudget documents, expected 1"
		return
	fi
	fields="$(availability)"
	if [ "$fields" = "minAvailable: 1" ]; then
		pass "$name"
	else
		fail "$name" "availability field is '${fields:-<none>}', expected 'minAvailable: 1'"
	fi
}

# check_invariants <case name> <extra helm template args...> asserts that the
# chart renders and that the PodDisruptionBudget carries exactly one usable
# availability field.
check_invariants() {
	name="$1"
	shift
	render --set webhook.replicaCount=2 "$@"
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	count="$(pdb_count)"
	if [ "$count" -ne 1 ]; then
		fail "$name" "rendered $count PodDisruptionBudget documents, expected 1"
		return
	fi
	fields="$(availability)"
	field_count="$(printf '%s\n' "$fields" | grep -c . || true)"
	if [ "$field_count" -ne 1 ]; then
		fail "$name" "found $field_count availability fields, expected exactly 1: ${fields:-<none>}"
		return
	fi
	key="${fields%%:*}"
	value="${fields#*: }"
	if ! valid_availability "$value"; then
		fail "$name" "$key is '${value}', expected a non-negative int32 or a percentage in [0, 100]"
		return
	fi
	pass "$name"
}

# check_fallback asserts an invalid value renders the safe chart default.
check_fallback() {
	name="$1"
	shift
	render --set webhook.replicaCount=2 "$@"
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	fields="$(availability)"
	if [ "$(pdb_count)" -eq 1 ] && [ "$fields" = "minAvailable: 1" ]; then
		pass "$name"
	else
		fail "$name" "availability field is '${fields:-<none>}', expected 'minAvailable: 1'"
	fi
}

# check_renders_only asserts the chart still renders for the value sets CI
# already covers.
check_renders_only() {
	name="$1"
	shift
	render "$@"
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	pass "$name"
}

if ! command -v helm >/dev/null 2>&1; then
	echo "helm not found on PATH" >&2
	exit 1
fi
if [ ! -f "$CHART_DIR/Chart.yaml" ]; then
	echo "no chart at $CHART_DIR (set CHART_DIR to the chart directory)" >&2
	exit 1
fi

printf 'chart-render invariants: %s\n\n' "$CHART_DIR"

# check_libsync_scope: libsync only copies two files, so it must not run
# privileged or mount the host root.
check_libsync_scope() {
	render --show-only templates/daemonset.yaml
	bad="$(grep -E 'privileged: true|mountPropagation|path: /$' "$rendered" || true)"
	if [ "$render_status" -ne 0 ]; then
		fail 'libsync DaemonSet renders' "$(cat "$workdir/stderr")"
	elif [ -n "$bad" ]; then
		fail 'libsync is not privileged and does not mount the host root' "$bad"
	else
		pass 'libsync is not privileged and does not mount the host root'
	fi
}

# check_certgen_image: the TLS hook Jobs pull the upstream certgen image.
check_certgen_image() {
	render
	want='image: registry.k8s.io/ingress-nginx/kube-webhook-certgen:'
	n="$(grep -c "$want" "$rendered" || true)"
	if [ "$render_status" -eq 0 ] && [ "$n" -eq 2 ]; then
		pass 'TLS hook Jobs use the upstream certgen image'
	else
		fail 'TLS hook Jobs use the upstream certgen image' "$(grep 'certgen' "$rendered")"
	fi
}

# check_webhook_restricted: the webhook pod meets the restricted Pod Security
# profile.
check_webhook_restricted() {
	render --show-only templates/webhook-deployment.yaml
	missing=''
	for want in 'allowPrivilegeEscalation: false' 'readOnlyRootFilesystem: true' 'drop: \["ALL"\]' 'type: RuntimeDefault'; do
		grep -q "$want" "$rendered" || missing="$missing $want"
	done
	if [ "$render_status" -eq 0 ] && [ -z "$missing" ]; then
		pass 'webhook pod meets the restricted profile'
	else
		fail 'webhook pod meets the restricted profile' "missing:$missing"
	fi
}

# check_root_daemonsets_hardened: libsync and the monitor need root for the cache
# dirs, but nothing else that root brings.
check_root_daemonsets_hardened() {
	for t in daemonset monitor-daemonset; do
		render --show-only "templates/$t.yaml" --set monitor.enabled=true
		missing=''
		for want in 'allowPrivilegeEscalation: false' 'readOnlyRootFilesystem: true' 'drop: \["ALL"\]' 'add: \["DAC_OVERRIDE", "FOWNER"\]' 'type: RuntimeDefault'; do
			grep -q "$want" "$rendered" || missing="$missing $want"
		done
		if [ "$render_status" -eq 0 ] && [ -z "$missing" ]; then
			pass "$t drops what it does not need"
		else
			fail "$t drops what it does not need" "missing:$missing"
		fi
	done
}

check_monitor_unprivileged() {
	render --show-only templates/monitor-daemonset.yaml --set monitor.enabled=true
	if [ "$render_status" -eq 0 ] && grep -q 'allowPrivilegeEscalation: false' "$rendered" &&
		! grep -qE 'privileged: true|SYS_ADMIN' "$rendered"; then
		pass 'monitor runs without privileged or SYS_ADMIN'
	else
		fail 'monitor runs without privileged or SYS_ADMIN' "$(grep -E 'privileged|SYS_ADMIN|allowPrivilegeEscalation' "$rendered")"
	fi
}

# check_ephemeral_webhook: ephemeral containers reach the webhook, and no label
# on the pod can turn that off.
check_ephemeral_webhook() {
	name='ephemeral containers are checked whatever the pod labels are'
	render --show-only templates/mutatingwebhookconfiguration.yaml
	entry="$(awk '/^  - name: / { on = /ephemeral/ } on' "$rendered")"
	if [ "$render_status" -eq 0 ] && grep -q 'pods/ephemeralcontainers' <<<"$entry" && ! grep -q objectSelector <<<"$entry"; then
		pass "$name"
	else
		fail "$name" "$entry"
	fi
}

# check_servicemonitor: the ServiceMonitor only renders when the cluster has the
# CRD, and it must keep the workload labels the monitor sets.
check_servicemonitor() {
	name='ServiceMonitor keeps the workload labels'
	render --show-only templates/monitor-servicemonitor.yaml --api-versions monitoring.coreos.com/v1 \
		--set monitor.enabled=true,monitor.serviceMonitor.enabled=true
	if [ "$render_status" -eq 0 ] && grep -q '^      honorLabels: true$' "$rendered"; then
		pass "$name"
	else
		fail "$name" "$(cat "$workdir/stderr" "$rendered")"
	fi
}

# check_hook_names: the API server rejects a Job name over 63 characters, and
# Helm runs the hooks in name order, so with a long release name the Jobs must be
# shortened together with the ServiceAccount they need.
check_hook_names() {
	name='hook Job names fit and sort after their ServiceAccount'
	render --set "fullnameOverride=$(printf '%063d' 0 | tr 0 a)"
	sa="$(awk '/^---/ { on = 0 } /^kind: ServiceAccount$/ { on = 1 } on && /^  name: .*-admission$/ { print $2 }' "$rendered")"
	jobs="$(awk '/^---/ { on = 0 } /^kind: Job$/ { on = 1 } on && /^  name: / { print $2; on = 0 }' "$rendered" | sort)"
	if [ "$render_status" -eq 0 ] && [ -n "$sa" ] && [ "${#sa}" -le 56 ] && [ "$jobs" = "$(printf '%s-create\n%s-patch' "$sa" "$sa")" ]; then
		pass "$name"
	else
		fail "$name" "ServiceAccount: $sa" "$jobs"
	fi
}

# check_libsync_install runs the rendered libsync script against a scratch
# tree: libvgpu.so must be replaced by rename (workloads keep the old inode
# mapped), and a cache directory kubelet created before the containers dir
# was opened must become writable for non-root workloads.
check_libsync_install() {
	name='libsync installs libvgpu.so by rename and repairs cache dirs'
	render --show-only templates/daemonset.yaml
	t="$workdir/libsync"
	mkdir -p "$t/art" "$t/host/containers/uid_main"
	chmod 0755 "$t/host/containers/uid_main"
	printf new >"$t/art/libvgpu.so"
	printf old >"$t/host/libvgpu.so"
	old_inode="$(ls -i "$t/host/libvgpu.so" | awk '{print $1}')"
	awk '
		/^[[:space:]]*- \|[[:space:]]*$/ { match($0, /^[[:space:]]*/); ind = RLENGTH + 2; on = 1; next }
		on { match($0, /^[[:space:]]*/); if ($0 != "" && RLENGTH < ind) exit; print substr($0, ind + 1) }
	' "$rendered" | sed -e "s#/host-vgpu#$t/host#g" \
		-e "s#/artifacts/#$t/art/#g" -e '/exec sleep infinity/d' >"$t/run.sh"
	out="$(sh "$t/run.sh" 2>&1)" || {
		fail "$name" "script failed: $out"
		return
	}
	new_inode="$(ls -i "$t/host/libvgpu.so" | awk '{print $1}')"
	if [ "$(cat "$t/host/libvgpu.so")" != new ] || [ "$new_inode" = "$old_inode" ]; then
		fail "$name" "libvgpu.so was rewritten in place (inode $old_inode -> $new_inode)"
	elif [ "$(ls -ld "$t/host/containers/uid_main" | cut -c1-10)" != drwxrwxrwx ]; then
		fail "$name" "early cache dir is not writable: $(ls -ld "$t/host/containers/uid_main")"
	else
		pass "$name"
	fi
}

# check_no_ld_so_preload asserts the chart no longer installs or mounts
# ld.so.preload. KAI-Scheduler loads libvgpu.so with LD_PRELOAD instead.
check_no_ld_so_preload() {
	name='chart does not install or mount ld.so.preload'
	render
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	if grep -q 'ld.so.preload\|ldpreload' "$rendered"; then
		fail "$name" "$(grep -n 'ld.so.preload\|ldpreload' "$rendered")"
	else
		pass "$name"
	fi
}

check_no_pdb
check_single_pdb_default
check_libsync_scope
check_libsync_install
check_no_ld_so_preload
check_certgen_image
check_hook_names
check_ephemeral_webhook
check_servicemonitor
check_webhook_restricted
check_monitor_unprivileged
check_root_daemonsets_hardened

check_invariants 'replicaCount=2 alone' --set webhook.replicaCount=2
check_invariants 'podDisruptionBudget.maxUnavailable=0' --set-string webhook.podDisruptionBudget.maxUnavailable=0
check_invariants 'podDisruptionBudget.maxUnavailable=1' --set-string webhook.podDisruptionBudget.maxUnavailable=1
check_invariants 'podDisruptionBudget.maxUnavailable=50%' --set-string webhook.podDisruptionBudget.maxUnavailable=50%
check_invariants 'podDisruptionBudget.maxUnavailable=100%' --set-string webhook.podDisruptionBudget.maxUnavailable=100%
check_invariants 'podDisruptionBudget.maxUnavailable=2147483647' --set-string webhook.podDisruptionBudget.maxUnavailable=2147483647
check_fallback 'podDisruptionBudget.maxUnavailable=2147483648 falls back' --set-string webhook.podDisruptionBudget.maxUnavailable=2147483648
check_fallback 'podDisruptionBudget.minAvailable=2147483648 falls back' --set-string webhook.podDisruptionBudget.minAvailable=2147483648
check_fallback 'podDisruptionBudget.maxUnavailable=999999999999999999999 falls back' --set-string webhook.podDisruptionBudget.maxUnavailable=999999999999999999999
check_invariants 'podDisruptionBudget.minAvailable=0' --set-string webhook.podDisruptionBudget.minAvailable=0
check_invariants 'podDisruptionBudget.minAvailable=2' --set-string webhook.podDisruptionBudget.minAvailable=2
check_invariants 'podDisruptionBudget={}' --set-json 'webhook.podDisruptionBudget={}'
check_invariants 'podDisruptionBudget=null' --set-json 'webhook.podDisruptionBudget=null'
check_invariants 'podDisruptionBudget.minAvailable=null' --set-json 'webhook.podDisruptionBudget.minAvailable=null'
check_invariants 'podDisruptionBudget.maxUnavailable= (empty)' --set-string 'webhook.podDisruptionBudget.maxUnavailable='
check_invariants 'podDisruptionBudget.maxUnavailable="" (quoted empty)' --set-string 'webhook.podDisruptionBudget.maxUnavailable=""'
check_invariants 'podDisruptionBudget.minAvailable="" (quoted empty)' --set-string 'webhook.podDisruptionBudget.minAvailable=""'
check_invariants 'podDisruptionBudget.maxUnavailable=abc' --set-string webhook.podDisruptionBudget.maxUnavailable=abc
check_invariants 'podDisruptionBudget.maxUnavailable=-1' --set-string webhook.podDisruptionBudget.maxUnavailable=-1
check_invariants 'podDisruptionBudget.maxUnavailable=150%' --set-string webhook.podDisruptionBudget.maxUnavailable=150%

check_renders_only 'CI value set: chart defaults render'
check_renders_only 'CI value set: optional values render' --set monitor.enabled=true,monitor.serviceMonitor.enabled=true,tls.certManager.enabled=true,tls.patch.enabled=false

# has_line <file> <exact line> is true when the file contains that line.
has_line() {
	grep -Fqx "$2" "$1"
}

# show_only_render <template> <extra helm template args...> renders one
# template into $rendered.
show_only_render() {
	template="$1"
	shift
	render --show-only "$template" "$@"
}

# check_common_labels_on_resource asserts resource metadata carries the
# common label and spec.selector does not (selectors must stay stable).
check_common_labels_on_resource() {
	name="$1"
	template="$2"
	shift 2
	show_only_render "$template" --set-json 'commonLabels={"team":"gpu"}' "$@"
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	if ! has_line "$rendered" "    team: gpu"; then
		fail "$name" "resource metadata is missing commonLabels team=gpu"
		return
	fi
	if awk '
		/^[[:space:]]+selector:[[:space:]]*$/ { in_sel = 1; next }
		in_sel && /^[[:space:]]{0,2}[a-zA-Z]/ { in_sel = 0 }
		in_sel && $0 ~ /^[[:space:]]+team:[[:space:]]*gpu[[:space:]]*$/ { found = 1 }
		END { exit found ? 0 : 1 }
	' "$rendered"; then
		fail "$name" "commonLabels leaked into spec.selector"
		return
	fi
	pass "$name"
}

# check_common_labels_on_pods asserts the pod template carries commonLabels
# in addition to a workload-specific podLabel.
check_common_labels_on_pods() {
	name="webhook pod template has commonLabels and podLabels"
	show_only_render templates/webhook-deployment.yaml \
		--set-json 'commonLabels={"team":"gpu"}' \
		--set-json 'webhook.podLabels={"sidecar.istio.io/inject":"false"}'
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	if has_line "$rendered" "        team: gpu" &&
		has_line "$rendered" "        sidecar.istio.io/inject: \"false\""; then
		pass "$name"
	else
		fail "$name" "pod template is missing commonLabels and/or webhook.podLabels"
	fi
}

# check_common_labels_on_jobs asserts Helm hook Jobs get commonLabels on the
# Job and on the pod template.
check_common_labels_on_jobs() {
	name="admission Job metadata and pod template have commonLabels"
	show_only_render templates/job-create-secret.yaml --set-json 'commonLabels={"team":"gpu"}'
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	if has_line "$rendered" "    team: gpu" && has_line "$rendered" "        team: gpu"; then
		pass "$name"
	else
		fail "$name" "Job metadata or pod template is missing commonLabels team=gpu"
	fi
}

# check_common_labels_default asserts an unset map does not inject a null
# commonLabels key or empty label block.
check_common_labels_default() {
	name="defaults do not render a team commonLabel"
	render
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	if grep -q 'team: gpu' "$rendered"; then
		fail "$name" "unexpected team: gpu label with chart defaults"
		return
	fi
	pass "$name"
}

# check_common_labels_no_duplicates asserts a key set in commonLabels and in a
# component's own labels renders once, with the component value, and that
# commonLabels cannot repeat or change a label the chart sets itself.
check_common_labels_no_duplicates() {
	name="commonLabels never repeat a label key"
	render --set monitor.enabled=true,monitor.serviceMonitor.enabled=true \
		--set-json 'commonLabels={"team":"gpu","app.kubernetes.io/name":"x","kai-resource-isolator.io/webhook":"x"}' \
		--set-json 'webhook.podLabels={"team":"web"}' \
		--set-json 'monitor.service.labels={"team":"svc"}'
	if [ "$render_status" -ne 0 ]; then
		fail "$name" "helm template exited $render_status"
		render_error
		return
	fi
	dups=$(awk '
		/^---/ { delete seen; next }
		/^[[:space:]]*labels:[[:space:]]*$/ { in_l = 1; ind = -1; delete seen; next }
		in_l {
			match($0, /^ */)
			if (ind < 0) ind = RLENGTH
			if (RLENGTH != ind || $0 !~ /:/) { in_l = 0; next }
			k = $1
			if (seen[k]++) print k
		}
	' "$rendered")
	if [ -n "$dups" ]; then
		fail "$name" "repeated keys:" $dups
	elif ! has_line "$rendered" "        team: web" || ! has_line "$rendered" "    team: svc"; then
		fail "$name" "component labels must win over commonLabels"
	elif grep -q 'app.kubernetes.io/name: x\|kai-resource-isolator.io/webhook: x' "$rendered"; then
		fail "$name" "commonLabels overrode a chart label"
	else
		pass "$name"
	fi
}

check_common_labels_default
check_common_labels_no_duplicates
check_common_labels_on_resource \
	'webhook Deployment metadata has commonLabels, selector does not' \
	templates/webhook-deployment.yaml
check_common_labels_on_resource \
	'libsync DaemonSet metadata has commonLabels, selector does not' \
	templates/daemonset.yaml
check_common_labels_on_resource \
	'webhook Service metadata has commonLabels, selector does not' \
	templates/webhook-service.yaml
check_common_labels_on_resource \
	'webhook PodDisruptionBudget metadata has commonLabels, selector does not' \
	templates/webhook-pdb.yaml --set webhook.replicaCount=2
check_common_labels_on_pods
check_common_labels_on_jobs
check_renders_only 'commonLabels render with optional values' \
	--set-json 'commonLabels={"team":"gpu","env":"prod"}' \
	--set monitor.enabled=true,monitor.serviceMonitor.enabled=true,tls.certManager.enabled=true,tls.patch.enabled=false

printf '\n%d passed, %d failed\n' "$pass_count" "$fail_count"
[ "$fail_count" -eq 0 ]
