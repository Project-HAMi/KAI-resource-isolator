/*
Copyright 2024 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v0

import (
	"runtime"
	"testing"
)

type specTest struct {
	name     string
	spec     *Spec
	input    int
	expected any
}

func TestSpec_DeviceNum(t *testing.T) {
	tests := []specTest{
		{name: "device num is 4", spec: &Spec{sr: &sharedRegionT{num: 4}}, expected: 4},
		{name: "device num is 8", spec: &Spec{sr: &sharedRegionT{num: 8}}, expected: 8},
		{name: "device num above maxDevices is clamped", spec: &Spec{sr: &sharedRegionT{num: 64}}, expected: maxDevices},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.DeviceNum()
			if actual != tt.expected {
				t.Errorf("DeviceNum() = %d, want %d", actual, tt.expected)
			}
		})
	}
}

func TestSpec_DeviceMemoryContextSize(t *testing.T) {
	tests := []specTest{
		{
			name: "device memory context size for index 1",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{contextSize: 100}, {contextSize: 200}}},
					{used: [16]deviceMemory{{contextSize: 300}, {contextSize: 400}}},
				},
			}},
			input:    1,
			expected: uint64(600),
		},
		{
			name: "device memory context size for index 0",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{contextSize: 100}, {contextSize: 200}}},
					{used: [16]deviceMemory{{contextSize: 300}, {contextSize: 400}}},
				},
			}},
			input:    0,
			expected: uint64(400),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.DeviceMemoryContextSize(tt.input)
			if actual != tt.expected {
				t.Errorf("DeviceMemoryContextSize(%d) = %d, want %d", tt.input, actual, tt.expected)
			}
		})
	}
}

func TestSpec_DeviceMemoryModuleSize(t *testing.T) {
	tests := []specTest{
		{
			name: "device memory module size for index 1",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{moduleSize: 100}, {moduleSize: 200}}},
					{used: [16]deviceMemory{{moduleSize: 300}, {moduleSize: 400}}},
				},
			}},
			input:    1,
			expected: uint64(600),
		},
		{
			name: "device memory module size for index 0",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{moduleSize: 100}, {moduleSize: 200}}},
					{used: [16]deviceMemory{{moduleSize: 300}, {moduleSize: 400}}},
				},
			}},
			input:    0,
			expected: uint64(400),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.DeviceMemoryModuleSize(tt.input)
			if actual != tt.expected {
				t.Errorf("DeviceMemoryModuleSize(%d) = %d, want %d", tt.input, actual, tt.expected)
			}
		})
	}
}

func TestSpec_DeviceMemoryBufferSize(t *testing.T) {
	tests := []specTest{
		{
			name: "device memory buffer size for index 1",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{bufferSize: 100}, {bufferSize: 200}}},
					{used: [16]deviceMemory{{bufferSize: 300}, {bufferSize: 400}}},
				},
			}},
			input:    1,
			expected: uint64(600),
		},
		{
			name: "device memory buffer size for index 0",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{bufferSize: 100}, {bufferSize: 200}}},
					{used: [16]deviceMemory{{bufferSize: 300}, {bufferSize: 400}}},
				},
			}},
			input:    0,
			expected: uint64(400),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.DeviceMemoryBufferSize(tt.input)
			if actual != tt.expected {
				t.Errorf("DeviceMemoryBufferSize(%d) = %d, want %d", tt.input, actual, tt.expected)
			}
		})
	}
}

func TestSpec_DeviceMemoryTotal(t *testing.T) {
	tests := []specTest{
		{
			name: "device memory total for index 1",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{total: 100}, {total: 200}}},
					{used: [16]deviceMemory{{total: 300}, {total: 400}}},
				},
			}},
			input:    1,
			expected: uint64(600),
		},
		{
			name: "device memory total for index 0",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{used: [16]deviceMemory{{total: 100}, {total: 200}}},
					{used: [16]deviceMemory{{total: 300}, {total: 400}}},
				},
			}},
			input:    0,
			expected: uint64(400),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.DeviceMemoryTotal(tt.input)
			if actual != tt.expected {
				t.Errorf("DeviceMemoryTotal(%d) = %d, want %d", tt.input, actual, tt.expected)
			}
		})
	}
}

func TestSpec_DeviceSmUtil(t *testing.T) {
	tests := []specTest{
		{
			name: "device sm util for index 1",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{deviceUtil: [16]deviceUtilization{{smUtil: 100}, {smUtil: 200}}},
					{deviceUtil: [16]deviceUtilization{{smUtil: 300}, {smUtil: 400}}},
				},
			}},
			input:    1,
			expected: uint64(600),
		},
		{
			name: "device sm util for index 0",
			spec: &Spec{sr: &sharedRegionT{
				num: 2,
				procs: [1024]shrregProcSlotT{
					{deviceUtil: [16]deviceUtilization{{smUtil: 100}, {smUtil: 200}}},
					{deviceUtil: [16]deviceUtilization{{smUtil: 300}, {smUtil: 400}}},
				},
			}},
			input:    0,
			expected: uint64(400),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.DeviceSmUtil(tt.input)
			if actual != tt.expected {
				t.Errorf("DeviceSmUtil(%d) = %d, want %d", tt.input, actual, tt.expected)
			}
		})
	}
}

func TestDeviceMemoryLimit(t *testing.T) {
	testCases := []struct {
		name          string
		idx           int
		expectedLimit uint64
	}{
		{"Test index 0", 0, 1024},
		{"Test index 1", 1, 2048},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			mockSR := &sharedRegionT{
				limit: [16]uint64{1024, 2048, 3072, 4096},
			}

			s := Spec{
				sr: mockSR,
			}

			limit := s.DeviceMemoryLimit(tc.idx)

			if limit != tc.expectedLimit {
				t.Errorf("DeviceMemoryLimit(%d) = %d; want %d", tc.idx, limit, tc.expectedLimit)
			}
		})
	}
}

func TestSpec_IsValidUUID(t *testing.T) {
	tests := []specTest{
		{
			name:     "valid UUID",
			spec:     &Spec{sr: &sharedRegionT{uuids: [16]uuid{{uuid: [96]byte{1}}}}},
			input:    0,
			expected: true,
		},
		{
			name:     "invalid UUID",
			spec:     &Spec{sr: &sharedRegionT{uuids: [16]uuid{{uuid: [96]byte{0}}}}},
			input:    0,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.IsValidUUID(tt.input)
			if actual != tt.expected {
				t.Errorf("IsValidUUID(%d) = %v, want %v", tt.input, actual, tt.expected)
			}
		})
	}
}

func TestSpec_DeviceUUID(t *testing.T) {
	tests := []specTest{
		{
			name:     "device UUID for index 0",
			spec:     &Spec{sr: &sharedRegionT{uuids: [16]uuid{{uuid: [96]byte{'a', 'b', 'c', 'd'}}}}},
			input:    0,
			expected: "abcd",
		},
		{
			name:     "device UUID for index 1",
			spec:     &Spec{sr: &sharedRegionT{uuids: [16]uuid{{uuid: [96]byte{'e', 'f', 'g', 'h'}}, {uuid: [96]byte{'i', 'j', 'k', 'l'}}}}},
			input:    1,
			expected: "ijkl",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.DeviceUUID(tt.input)
			if actual[:4] != tt.expected {
				t.Errorf("DeviceUUID(%d) = %s, want %s", tt.input, actual[:4], tt.expected)
			}
		})
	}
}

func TestSpec_LastKernelTime(t *testing.T) {
	tests := []specTest{
		{
			name: "last kernel time",
			spec: &Spec{
				sr: &sharedRegionT{},
			},
			expected: int64(0),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := tt.spec.LastKernelTime()
			if actual != tt.expected {
				t.Errorf("LastKernelTime() = %d, want %d", actual, tt.expected)
			}
		})
	}
}

// The process table is 1.2 MB, so a read must not copy it to the stack.
func TestSpec_ReadsInPlace(t *testing.T) {
	s := Spec{sr: &sharedRegionT{}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	done := make(chan struct{})
	go func() {
		s.DeviceMemoryTotal(0)
		runtime.ReadMemStats(&after)
		close(done)
	}()
	<-done
	if after.StackInuse > before.StackInuse+512<<10 {
		t.Errorf("DeviceMemoryTotal grew the stack from %d to %d bytes", before.StackInuse, after.StackInuse)
	}
}
