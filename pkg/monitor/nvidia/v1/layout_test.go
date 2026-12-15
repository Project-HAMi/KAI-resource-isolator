/*
Copyright The HAMi Authors.
SPDX-License-Identifier: Apache-2.0
*/

package v1

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

const header = "../../../../libvgpu/src/multiprocess/multiprocess_memory_limit.h"

// TestLayoutMatchesHeader compiles the libvgpu header the image ships and
// checks that every field the monitor reads sits at the same offset in Go, so
// a HAMi-core bump that moves one fails here instead of producing wrong
// metrics.
func TestLayoutMatchesHeader(t *testing.T) {
	// CI checks out the submodule and has a compiler, so it must not skip.
	skip := t.Skip
	if os.Getenv("CI") != "" {
		skip = t.Fatal
	}
	if _, err := os.Stat(header); err != nil {
		skip("libvgpu submodule not checked out")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		skip("no C compiler")
	}
	dir := t.TempDir()
	src, err := filepath.Abs(header)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"cuda.h":          "typedef struct CUctx_st *CUcontext;\n",
		"static_config.h": "",
		"layout.c": `#include <stdio.h>
#include "` + src + `"
#define P(n, v) printf("%s %zu\n", n, (size_t)(v))
int main(void) {
	P("region", sizeof(shared_region_t));
	P("region.initializedFlag", offsetof(shared_region_t, initialized_flag));
	P("region.majorVersion", offsetof(shared_region_t, major_version));
	P("region.minorVersion", offsetof(shared_region_t, minor_version));
	P("region.ownerPid", offsetof(shared_region_t, owner_pid));
	P("region.sem", offsetof(shared_region_t, sem));
	P("region.num", offsetof(shared_region_t, device_num));
	P("region.uuids", offsetof(shared_region_t, uuids));
	P("region.limit", offsetof(shared_region_t, limit));
	P("region.smLimit", offsetof(shared_region_t, sm_limit));
	P("region.procs", offsetof(shared_region_t, procs));
	P("region.procnum", offsetof(shared_region_t, proc_num));
	P("region.lastKernelTime", offsetof(shared_region_t, last_kernel_time));
	P("slot", sizeof(shrreg_proc_slot_t));
	P("slot.pid", offsetof(shrreg_proc_slot_t, pid));
	P("slot.used", offsetof(shrreg_proc_slot_t, used));
	P("slot.monitorused", offsetof(shrreg_proc_slot_t, monitorused));
	P("slot.deviceUtil", offsetof(shrreg_proc_slot_t, device_util));
	P("slot.status", offsetof(shrreg_proc_slot_t, status));
	P("memory", sizeof(device_memory_t));
	P("memory.contextSize", offsetof(device_memory_t, context_size));
	P("memory.moduleSize", offsetof(device_memory_t, module_size));
	P("memory.bufferSize", offsetof(device_memory_t, data_size));
	P("memory.total", offsetof(device_memory_t, total));
	P("util", sizeof(device_util_t));
	P("util.smUtil", offsetof(device_util_t, sm_util));
	return 0;
}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "layout")
	if out, err := exec.Command(cc, "-I", dir, "-I", filepath.Join(filepath.Dir(src), ".."), "-o", bin, filepath.Join(dir, "layout.c")).CombinedOutput(); err != nil {
		t.Fatalf("compile: %v\n%s", err, out)
	}
	out, err := exec.Command(bin).Output()
	if err != nil {
		t.Fatal(err)
	}

	var r sharedRegionT
	var s shrregProcSlotT
	var m deviceMemory
	var u deviceUtilization
	want := map[string]uintptr{
		"region":                 unsafe.Sizeof(r),
		"region.initializedFlag": unsafe.Offsetof(r.initializedFlag),
		"region.majorVersion":    unsafe.Offsetof(r.majorVersion),
		"region.minorVersion":    unsafe.Offsetof(r.minorVersion),
		"region.ownerPid":        unsafe.Offsetof(r.ownerPid),
		"region.sem":             unsafe.Offsetof(r.sem),
		"region.num":             unsafe.Offsetof(r.num),
		"region.uuids":           unsafe.Offsetof(r.uuids),
		"region.limit":           unsafe.Offsetof(r.limit),
		"region.smLimit":         unsafe.Offsetof(r.smLimit),
		"region.procs":           unsafe.Offsetof(r.procs),
		"region.procnum":         unsafe.Offsetof(r.procnum),
		"region.lastKernelTime":  unsafe.Offsetof(r.lastKernelTime),
		"slot":                   unsafe.Sizeof(s),
		"slot.pid":               unsafe.Offsetof(s.pid),
		"slot.used":              unsafe.Offsetof(s.used),
		"slot.monitorused":       unsafe.Offsetof(s.monitorused),
		"slot.deviceUtil":        unsafe.Offsetof(s.deviceUtil),
		"slot.status":            unsafe.Offsetof(s.status),
		"memory":                 unsafe.Sizeof(m),
		"memory.contextSize":     unsafe.Offsetof(m.contextSize),
		"memory.moduleSize":      unsafe.Offsetof(m.moduleSize),
		"memory.bufferSize":      unsafe.Offsetof(m.bufferSize),
		"memory.total":           unsafe.Offsetof(m.total),
		"util":                   unsafe.Sizeof(u),
		"util.smUtil":            unsafe.Offsetof(u.smUtil),
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		name, v, _ := strings.Cut(sc.Text(), " ")
		c, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("parse %q: %v", sc.Text(), err)
		}
		g, ok := want[name]
		if !ok {
			t.Fatalf("unexpected line %q", sc.Text())
		}
		if uint64(g) != c {
			t.Errorf("%s: Go %d, C %d", name, g, c)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("not reported by the C side: %v", want)
	}
}
