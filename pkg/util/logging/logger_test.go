/*
Copyright 2022 The Katalyst Authors.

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

package logging

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/klog/v2"
)

func TestNewCustomLogger(t *testing.T) {
	t.Parallel()
	if !runIsolatedLoggerTest(t) {
		return
	}
	checkNewCustomLogger(t)
}

func checkNewCustomLogger(t *testing.T) {
	t.Helper()
	testCases := []struct {
		name                      string
		logDir                    string
		maxSizeMB                 int
		maxAge                    int
		maxBackups                int
		bufferSize                int
		expectedDiodeWritersCount int
	}{
		{
			name:                      "Disabled logger (logDir is empty)",
			logDir:                    "",
			maxSizeMB:                 10,
			maxAge:                    0,
			maxBackups:                10,
			bufferSize:                1024,
			expectedDiodeWritersCount: 0,
		},
		{
			name:                      "Synchronous logger (bufferSize=0)",
			logDir:                    t.TempDir(),
			maxSizeMB:                 1,
			maxAge:                    1,
			maxBackups:                1,
			bufferSize:                0,
			expectedDiodeWritersCount: 0,
		},
		{
			name:                      "Asynchronous logger with synchronous Fatal",
			logDir:                    t.TempDir(),
			maxSizeMB:                 1,
			maxAge:                    1,
			maxBackups:                1,
			bufferSize:                1024,
			expectedDiodeWritersCount: 3,
		},
	}
	// Constructors and Shutdown change process-global klog outputs; isolate each
	// case instead of running them concurrently against the same logging state.
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			state := klog.CaptureState()
			defer state.Restore()
			if tc.expectedDiodeWritersCount != 0 {
				testAsyncLogFlags(t)
			}
			logger, err := NewCustomLogger(testLoggerContext(), tc.logDir, tc.maxSizeMB, tc.maxAge, tc.maxBackups, tc.bufferSize)
			if err != nil {
				t.Fatal(err)
			}
			assert.NotNil(t, logger)
			assert.Len(t, logger.asyncWriters, tc.expectedDiodeWritersCount)
			assert.Equal(t, tc.expectedDiodeWritersCount > 0, logger.reportStop != nil)
			assert.NotPanics(t, func() { logger.Shutdown() })
		})
	}
}
