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
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog/diode"
	"gopkg.in/natefinch/lumberjack.v2"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
)

type SeverityName string

const (
	InfoSeverity    SeverityName = "INFO"
	WarningSeverity SeverityName = "WARNING"
	ErrorSeverity   SeverityName = "ERROR"
	FatalSeverity   SeverityName = "FATAL"
)

const (
	metricsNameNumDroppedInfoLogs    = "number_of_dropped_info_logs"
	metricsNameNumDroppedWarningLogs = "number_of_dropped_warning_logs"
	metricsNameNumDroppedErrorLogs   = "number_of_dropped_error_logs"
	dropReportInterval               = 5 * time.Second
	fatalDrainTimeout                = time.Second
)

var (
	basePath                  = filepath.Base(os.Args[0])
	defaultInfoLogFileName    = fmt.Sprintf("%s.%s.log", basePath, InfoSeverity)
	defaultWarningLogFileName = fmt.Sprintf("%s.%s.log", basePath, WarningSeverity)
	defaultErrorLogFileName   = fmt.Sprintf("%s.%s.log", basePath, ErrorSeverity)
	defaultFatalLogFileName   = fmt.Sprintf("%s.%s.log", basePath, FatalSeverity)
)

var logInfos = [...]struct {
	severity    SeverityName
	fileName    string
	metricsName string
}{
	{InfoSeverity, defaultInfoLogFileName, metricsNameNumDroppedInfoLogs},
	{WarningSeverity, defaultWarningLogFileName, metricsNameNumDroppedWarningLogs},
	{ErrorSeverity, defaultErrorLogFileName, metricsNameNumDroppedErrorLogs},
	// Publish Fatal last: its writer reads the completed async writer list.
	{FatalSeverity, defaultFatalLogFileName, ""},
}

type CustomLogger struct {
	asyncWriters []*asyncLogWriter
	fatalWriter  *fatalLogWriter
	reportStop   chan struct{}
	stopReport   sync.Once
}

type writerOnly struct {
	io.Writer
}

type asyncLogWriter struct {
	dropped   *int64
	metric    string
	mu        sync.RWMutex
	sink      io.Writer
	writer    diode.Writer
	drained   bool
	closed    bool
	skipWrite uint32
	drainOnce sync.Once
	closeOnce sync.Once
	closeErr  error
}

func (w *asyncLogWriter) Write(p []byte) (int, error) {
	// A timed-out Fatal drain may still hold mu in a blocked sink. klog's
	// fallthrough must bypass that lock and sink so the process can exit.
	if atomic.LoadUint32(&w.skipWrite) != 0 {
		return len(p), nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return len(p), nil
	}
	if w.drained {
		return w.sink.Write(p)
	}
	return w.writer.Write(p)
}

func (w *asyncLogWriter) Drain() {
	w.drainOnce.Do(func() {
		// Keep producers out while the poller drains. Afterwards klog can
		// still write the Fatal record and stack to this severity's sink.
		w.mu.Lock()
		defer w.mu.Unlock()
		// writerOnly hides Close, so closing the diode only joins its poller.
		_ = w.writer.Close()
		w.drained = true
	})
}

func (w *asyncLogWriter) Close() error {
	w.Drain()
	w.closeOnce.Do(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.closed = true
		if closer, ok := w.sink.(io.Closer); ok {
			w.closeErr = closer.Close()
		}
	})
	return w.closeErr
}

type fatalLogWriter struct {
	logger    *CustomLogger
	sink      io.Writer
	drainOnce sync.Once
	mu        sync.Mutex
}

func (w *fatalLogWriter) Write(p []byte) (int, error) {
	// Persist the Fatal record even when a lower severity poller is stuck.
	w.mu.Lock()
	if w.sink == nil {
		w.mu.Unlock()
		return len(p), nil
	}
	n, err := w.sink.Write(p)
	w.mu.Unlock()
	w.drainOnce.Do(w.drainAsyncWriters)
	return n, err
}

func (w *fatalLogWriter) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if closer, ok := w.sink.(io.Closer); ok {
		_ = closer.Close()
	}
	w.sink = nil
}

func (w *fatalLogWriter) drainAsyncWriters() {
	writers := w.logger.asyncWriters
	done := make(chan struct{}, len(writers))
	for _, writer := range writers {
		go func(writer *asyncLogWriter) {
			writer.Drain()
			done <- struct{}{}
		}(writer)
	}
	// klog calls this under its output lock. Use one deadline for all queues;
	// neither a poller nor klog's subsequent lower severity writes may hold up
	// exit once it expires. The process exits without joining blocked workers.
	timer := time.NewTimer(fatalDrainTimeout)
	defer timer.Stop()
	for range writers {
		select {
		case <-done:
		case <-timer.C:
			for _, writer := range writers {
				atomic.StoreUint32(&writer.skipWrite, 1)
			}
			return
		}
	}
}

// NewCustomLogger installs custom outputs after startup flags have been parsed.
// Async mode validates those flags before changing outputs or starting workers.
func NewCustomLogger(
	agentCtx *agent.GenericContext, logDir string, maxSizeMB, maxAge, maxBackups, bufferSize int,
) (*CustomLogger, error) {
	customLogger := &CustomLogger{}
	if logDir == "" {
		return customLogger, nil
	}

	async := bufferSize > 0
	var emitter metrics.MetricEmitter
	if async {
		if err := validateAsyncLogFlags(); err != nil {
			return nil, err
		}
		if err := prepareAsyncLogFiles(logDir); err != nil {
			return nil, err
		}
		emitter = agentCtx.EmitterPool.GetDefaultMetricsEmitter()
		customLogger.reportStop = make(chan struct{})
	}
	for _, info := range logInfos {
		sink := &lumberjack.Logger{
			Filename:   filepath.Join(logDir, info.fileName),
			MaxSize:    maxSizeMB,
			MaxAge:     maxAge,
			MaxBackups: maxBackups,
		}

		var output io.Writer = sink
		if async {
			if info.severity == FatalSeverity {
				customLogger.fatalWriter = &fatalLogWriter{logger: customLogger, sink: sink}
				output = customLogger.fatalWriter
			} else {
				writer := newAsyncLogWriter(sink, bufferSize, info.metricsName)
				customLogger.asyncWriters = append(customLogger.asyncWriters, writer)
				output = writer
			}
		}
		klog.SetOutputBySeverity(string(info.severity), output)
	}
	if async {
		go wait.Until(func() { customLogger.reportDroppedLogs(emitter) }, dropReportInterval, customLogger.reportStop)
	}
	klog.Infof("custom logger is enabled with buffer size %d (Fatal is synchronous)", bufferSize)

	return customLogger, nil
}

// Lumberjack opens lazily and diode discards sink errors. Check every
// destination before installing any writer, since async mode has no ordinary
// stderr fallback. The files use the same creation modes as Lumberjack.
func prepareAsyncLogFiles(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("prepare async log directory: %w", err)
	}
	for _, info := range logInfos {
		name := filepath.Join(dir, info.fileName)
		stat, err := os.Stat(name)
		if err == nil && !stat.Mode().IsRegular() {
			return fmt.Errorf("async log destination %q is not a regular file", name)
		}
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("check async log destination: %w", err)
		}
		// O_NONBLOCK also avoids waiting on a FIFO swapped in after Stat.
		file, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0o600)
		if err != nil {
			return fmt.Errorf("open async log destination: %w", err)
		}
		stat, err = file.Stat()
		closeErr := file.Close()
		if err != nil {
			return fmt.Errorf("check opened async log destination: %w", err)
		}
		if !stat.Mode().IsRegular() {
			return fmt.Errorf("async log destination %q is not a regular file", name)
		}
		if closeErr != nil {
			return fmt.Errorf("close async log destination: %w", closeErr)
		}
	}
	return nil
}

func validateAsyncLogFlags() error {
	// InitFlags shares klog's live flag values. Only read them after CLI parsing;
	// changing them here can race with logging and override explicit settings.
	flags := flag.NewFlagSet("custom-logger", flag.ContinueOnError)
	klog.InitFlags(flags)
	// Lower severities must not synchronously duplicate to stderr. Native
	// single-file routing must also be disabled so Fatal reaches its writer.
	const fatalThresholdValue = "3" // klog severityValue.String encodes FATAL as 3.
	for _, check := range [...]struct{ name, value, label string }{
		{"logtostderr", "false", "false"},
		{"alsologtostderr", "false", "false"},
		{"stderrthreshold", fatalThresholdValue, "FATAL"},
		{"log_file", "", "(empty)"},
	} {
		f := flags.Lookup(check.name)
		if f == nil {
			return fmt.Errorf("asynchronous custom logging requires klog flag --%s", check.name)
		}
		if got := f.Value.String(); got != check.value {
			return fmt.Errorf("asynchronous custom logging requires --%s=%s (got %q)", check.name, check.label, got)
		}
	}
	return nil
}

func newAsyncLogWriter(sink io.Writer, bufferSize int, metricName string) *asyncLogWriter {
	dropped := new(int64)
	return &asyncLogWriter{
		sink:    sink,
		dropped: dropped,
		metric:  metricName,
		writer: diode.NewWriter(writerOnly{sink}, bufferSize, 10*time.Millisecond, func(missed int) {
			// Fatal waits for this poller while holding klog's output lock.
			// Metric emitters may log errors and must run outside that wait path.
			atomic.AddInt64(dropped, int64(missed))
		}),
	}
}

func (a *CustomLogger) reportDroppedLogs(emitter metrics.MetricEmitter) {
	// Report drops per interval on a best-effort basis. Neither drain nor
	// shutdown flushes these metrics: the emitter may wait on klog's lock.
	for _, writer := range a.asyncWriters {
		select {
		case <-a.reportStop:
			return
		default:
		}
		if count := atomic.SwapInt64(writer.dropped, 0); count != 0 {
			_ = emitter.StoreInt64(writer.metric, count, metrics.MetricTypeNameRaw)
		}
	}
}

func (a *CustomLogger) Shutdown() {
	if a.reportStop != nil {
		// Stop future reports without joining an in-flight emitter call.
		a.stopReport.Do(func() { close(a.reportStop) })
	}
	klog.Info("[Shutdown] async writer is shutting down...")
	klog.Flush()
	// klog keeps the registered writers. Close their sinks and leave those
	// writers inert so late producers cannot reopen the files.
	for _, writer := range a.asyncWriters {
		writer.Close()
	}
	if a.fatalWriter != nil {
		a.fatalWriter.close()
	}
}
