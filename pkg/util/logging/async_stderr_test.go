/*
Copyright 2026 The Katalyst Authors.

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
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"gopkg.in/natefinch/lumberjack.v2"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"

	baseoptions "github.com/kubewharf/katalyst-core/cmd/base/options"
	"github.com/kubewharf/katalyst-core/pkg/config/generic"

	katalystbase "github.com/kubewharf/katalyst-core/cmd/base"
	"github.com/kubewharf/katalyst-core/cmd/katalyst-agent/app/agent"
	"github.com/kubewharf/katalyst-core/pkg/metrics"
	metricspool "github.com/kubewharf/katalyst-core/pkg/metrics/metrics-pool"
	"github.com/kubewharf/katalyst-core/pkg/util/general"
)

// A logger constructor mutates process-global klog state. Run each parallel
// test in its own process rather than serialize the suite with a mutex or let
// independent tests replace one another's outputs.
func runIsolatedLoggerTest(t *testing.T) bool {
	t.Helper()
	const childEnv = "KATALYST_LOGGER_ISOLATED_TEST"
	if os.Getenv(childEnv) == t.Name() {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"="+t.Name())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated logger test: %v\n%s", err, output)
	}
	t.Logf("isolated logger test output:\n%s", output)
	return false
}

func testLoggerContext() *agent.GenericContext {
	return &agent.GenericContext{GenericContext: &katalystbase.GenericContext{EmitterPool: metricspool.DummyMetricsEmitterPool{}}}
}

func testLogFlags(t *testing.T) *flag.FlagSet {
	t.Helper()
	state := klog.CaptureState()
	t.Cleanup(state.Restore)
	fs := flag.NewFlagSet("logger-test", flag.ContinueOnError)
	klog.InitFlags(fs)
	for key, value := range map[string]string{"logtostderr": "false", "alsologtostderr": "false", "stderrthreshold": "ERROR"} {
		if err := fs.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	return fs
}

func testAsyncLogFlags(t *testing.T) *flag.FlagSet {
	t.Helper()
	fs := testLogFlags(t)
	if err := fs.Set("stderrthreshold", "FATAL"); err != nil {
		t.Fatal(err)
	}
	return fs
}

func mustNewCustomLogger(t *testing.T, dir string, buffer int) *CustomLogger {
	t.Helper()
	logger, err := NewCustomLogger(testLoggerContext(), dir, 10, 0, 1, buffer)
	if err != nil {
		t.Fatal(err)
	}
	return logger
}

func TestAsyncCustomLoggerIsolatesStderrAndKeepsErrors(t *testing.T) {
	t.Parallel()
	if !runIsolatedLoggerTest(t) {
		return
	}
	testAsyncLogFlags(t)
	dir := t.TempDir()
	logger := mustNewCustomLogger(t, dir, 10000)
	wantMetricByFile := map[string]string{
		defaultInfoLogFileName:    "number_of_dropped_info_logs",
		defaultWarningLogFileName: "number_of_dropped_warning_logs",
		defaultErrorLogFileName:   "number_of_dropped_error_logs",
	}
	for _, writer := range logger.asyncWriters {
		sink, ok := writer.sink.(*lumberjack.Logger)
		if !ok {
			t.Fatalf("unexpected async sink %T", writer.sink)
		}
		file := filepath.Base(sink.Filename)
		if want, ok := wantMetricByFile[file]; !ok || writer.metric != want {
			t.Fatalf("%s reports under %q, want %q", file, writer.metric, want)
		}
		delete(wantMetricByFile, file)
	}
	if len(wantMetricByFile) != 0 {
		t.Fatalf("missing async metrics: %v", wantMetricByFile)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = w
	done := make(chan struct{})
	drained := make(chan struct{})
	var stderr bytes.Buffer
	// Build the payload before releasing producers. It remains large enough to
	// block a pipe write without making race/coverage string formatting the
	// dominant part of the isolation deadline.
	payload := strings.Repeat("x", 128<<10)
	// Each producer reaches the barrier before release. The unread pipe must not
	// delay ERROR or the following independent INFO record.
	const producers = 8
	start := make(chan struct{})
	var ready, writers sync.WaitGroup
	ready.Add(producers)
	writers.Add(producers)
	markers := make([]string, producers)
	for i := 0; i < producers; i++ {
		marker := fmt.Sprintf("async-error-preserved-%d-END", i)
		markers[i] = marker
		go func(marker string) {
			defer writers.Done()
			ready.Done()
			<-start
			general.ErrorS(errors.New("injected error"), marker+payload)
			general.InfoS("independent-log-preserved-" + marker)
		}(marker)
	}
	ready.Wait()
	close(start)
	go func() { writers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		go func() { io.Copy(&stderr, r); close(drained) }()
		<-done
		w.Close()
		<-drained
		os.Stderr = original
		r.Close()
		logger.Shutdown()
		t.Fatal("async ERROR blocked on synchronous stderr and prevented independent log")
	}
	go func() { io.Copy(&stderr, r); close(drained) }()
	w.Close()
	<-drained
	os.Stderr = original
	r.Close()
	logger.Shutdown()
	if stderr.Len() != 0 {
		t.Fatalf("async logger duplicated %d bytes to stderr", stderr.Len())
	}
	for _, name := range []string{defaultErrorLogFileName, defaultInfoLogFileName} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("missing log %q: %v", name, err)
		}
		for _, marker := range markers {
			mark := marker
			if name == defaultInfoLogFileName {
				mark = "independent-log-preserved-" + marker
			}
			if !bytes.Contains(b, []byte(mark)) {
				t.Fatalf("missing producer log %q in %s", mark, name)
			}
		}
	}
}

func TestCustomLoggerLeavesNonAsyncStderrSettings(t *testing.T) {
	t.Parallel()
	if !runIsolatedLoggerTest(t) {
		return
	}
	checkNonAsyncStderrSettings(t)
}

func TestAsyncLoggerAcceptsLegacyStartupOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		extra     []string
		buffer    int
		customDir bool
		threshold string
		reject    bool
	}{
		{name: "unspecified threshold", buffer: 64, customDir: true, threshold: "3"},
		{name: "explicit fatal", extra: []string{"--stderrthreshold=FATAL"}, buffer: 64, customDir: true, threshold: "3"},
		{name: "explicit error", extra: []string{"--stderrthreshold=ERROR"}, buffer: 64, customDir: true, threshold: "2", reject: true},
		{name: "explicit stderr duplicate", extra: []string{"--alsologtostderr=true"}, buffer: 64, customDir: true, threshold: "3", reject: true},
		{name: "synchronous", customDir: true, threshold: "2"},
		{name: "native logging", buffer: 64, threshold: "2"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !runIsolatedLoggerTest(t) {
				return
			}
			testLogFlags(t)
			opt := baseoptions.NewGenericOptions()
			fss := &cliflag.NamedFlagSets{}
			opt.AddFlags(fss)
			// Production adapters parse an aggregate set, not the original set.
			fs := pflag.NewFlagSet("agent", pflag.ContinueOnError)
			for _, group := range fss.FlagSets {
				fs.AddFlagSet(group)
			}
			dir := ""
			if tc.customDir {
				dir = t.TempDir()
			}
			args := append([]string{
				"--logtostderr=false", "--custom_log_dir=" + dir,
				fmt.Sprintf("--log-buffer-size=%d", tc.buffer),
			}, tc.extra...)
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			conf := generic.NewGenericConfiguration()
			if err := opt.ApplyTo(conf); err != nil {
				t.Fatal(err)
			}
			threshold := fs.Lookup("stderrthreshold")
			if got := threshold.Value.String(); got != tc.threshold {
				t.Fatalf("startup threshold = %s, want %s", got, tc.threshold)
			}
			logger, err := NewCustomLogger(testLoggerContext(), conf.CustomLogDir,
				conf.LogFileMaxSize, conf.LogFileMaxAge, conf.LogFileMaxBackups, conf.LogBufferSize)
			if tc.reject {
				if logger != nil || err == nil {
					t.Fatalf("explicit conflicting startup accepted: logger=%v error=%v", logger != nil, err)
				}
			} else {
				if err != nil || logger == nil {
					t.Fatalf("legacy startup rejected: %v", err)
				}
				logger.Shutdown()
			}
			if threshold.Value.String() != tc.threshold {
				t.Fatal("logger constructor mutated the startup threshold")
			}
		})
	}
}

func TestAsyncCustomLoggerDoesNotMutateFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, flag, value string
		reject            bool
	}{
		{"symbolic threshold", "stderrthreshold", "FATAL", false},
		{"numeric threshold", "stderrthreshold", "3", false},
		{"stderr only", "logtostderr", "true", true},
		{"stderr duplicate", "alsologtostderr", "true", true},
		{"low threshold", "stderrthreshold", "ERROR", true},
		{"single file", "log_file", filepath.Join(t.TempDir(), "native.log"), true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !runIsolatedLoggerTest(t) {
				return
			}
			fs := testAsyncLogFlags(t)
			if err := fs.Set(tc.flag, tc.value); err != nil {
				t.Fatal(err)
			}
			settings := func() [4]string {
				return [4]string{
					fs.Lookup("logtostderr").Value.String(),
					fs.Lookup("alsologtostderr").Value.String(),
					fs.Lookup("stderrthreshold").Value.String(),
					fs.Lookup("log_file").Value.String(),
				}
			}
			before := settings()
			var priorOutput bytes.Buffer
			klog.SetOutput(&priorOutput)
			started, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				klog.Info("startup log")
				close(started)
				for {
					select {
					case <-stop:
						return
					default:
						klog.Info("concurrent startup log")
						runtime.Gosched()
					}
				}
			}()
			<-started
			dir := t.TempDir()
			logger, err := NewCustomLogger(testLoggerContext(), dir, 10, 0, 1, 64)
			close(stop)
			<-done
			if logger != nil {
				logger.Shutdown()
			}
			if tc.reject {
				if logger != nil || err == nil || !strings.Contains(err.Error(), "--"+tc.flag+"=") {
					t.Fatalf("want rejection naming --%s, got logger=%v err=%v", tc.flag, logger != nil, err)
				}
				if tc.flag != "logtostderr" {
					klog.Info("still uses prior output")
					if !strings.Contains(priorOutput.String(), "still uses prior output") {
						t.Error("invalid configuration replaced the existing output")
					}
				}
			} else if err != nil || logger == nil {
				t.Fatalf("valid configuration rejected: %v", err)
			}
			if after := settings(); after != before {
				t.Fatalf("construction/shutdown changed settings: %v -> %v", before, after)
			}
		})
	}
}

func checkNonAsyncStderrSettings(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name, dir string
		buffer    int
	}{{"no custom directory", "", 10000}, {"sync custom directory", t.TempDir(), 0}} {
		t.Run(tc.name, func(t *testing.T) {
			fs := testLogFlags(t)
			if err := fs.Set("alsologtostderr", "true"); err != nil {
				t.Fatal(err)
			}
			before := []string{fs.Lookup("logtostderr").Value.String(), fs.Lookup("alsologtostderr").Value.String(), fs.Lookup("stderrthreshold").Value.String()}
			logger := mustNewCustomLogger(t, tc.dir, tc.buffer)
			logger.Shutdown()
			after := []string{fs.Lookup("logtostderr").Value.String(), fs.Lookup("alsologtostderr").Value.String(), fs.Lookup("stderrthreshold").Value.String()}
			for i := range before {
				if before[i] != after[i] {
					t.Fatalf("non-async setting changed: %v -> %v", before, after)
				}
			}
		})
	}
}

func TestCustomLoggerFatalWritesAndExits(t *testing.T) {
	t.Parallel()
	const childEnv = "KATALYST_LOGGER_FATAL_TEST_DIR"
	if dir := os.Getenv(childEnv); dir != "" {
		testAsyncLogFlags(t)
		_ = mustNewCustomLogger(t, dir, 10000)
		general.ErrorS(errors.New("queued-before-fatal"), "error-before-fatal")
		klog.Fatal("fatal-log-preserved")
		return
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCustomLoggerFatalWritesAndExits$")
	cmd.Env = append(os.Environ(), childEnv+"="+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 255 {
		t.Fatalf("Fatal exit changed: %v", err)
	}
	if !bytes.Contains(stderr.Bytes(), []byte("fatal-log-preserved")) {
		t.Fatal("Fatal not written to stderr")
	}
	b, err := os.ReadFile(filepath.Join(dir, defaultFatalLogFileName))
	if err != nil || !bytes.Contains(b, []byte("fatal-log-preserved")) {
		t.Fatalf("Fatal not stored in fatal file: %v", err)
	}
	for _, name := range []string{defaultErrorLogFileName, defaultWarningLogFileName, defaultInfoLogFileName} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Contains(b, []byte("error-before-fatal")) {
			t.Fatalf("queued ERROR not stored in %s: %v", name, err)
		}
		if !bytes.Contains(b, []byte("fatal-log-preserved")) {
			t.Fatalf("Fatal not propagated to %s", name)
		}
	}
}

func TestCustomLoggerFatalExitsWithBlockedAsyncSink(t *testing.T) {
	t.Parallel()
	const childEnv = "KATALYST_LOGGER_BLOCKED_FATAL_DIR"
	if dir := os.Getenv(childEnv); dir != "" {
		testAsyncLogFlags(t)
		sink := &blockedLogSink{entered: make(chan struct{}), release: make(chan struct{})}
		writer := newAsyncLogWriter(sink, 4, "")
		logger := &CustomLogger{asyncWriters: []*asyncLogWriter{writer}}
		fatalFile, err := os.Create(filepath.Join(dir, "fatal.log"))
		if err != nil {
			t.Fatal(err)
		}
		klog.SetOutputBySeverity(string(InfoSeverity), writer)
		klog.SetOutputBySeverity(string(WarningSeverity), io.Discard)
		klog.SetOutputBySeverity(string(ErrorSeverity), io.Discard)
		klog.SetOutputBySeverity(string(FatalSeverity), &fatalLogWriter{logger: logger, sink: fatalFile})
		klog.Info("block the async sink")
		<-sink.entered
		ready := os.NewFile(3, "fatal-ready")
		if _, err := ready.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		_ = ready.Close()
		klog.Fatal("fatal-with-blocked-async-sink")
		return
	}
	dir := t.TempDir()
	// Child initialization is not part of the bounded Fatal-drain contract.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readyRead.Close()
	defer readyWrite.Close()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCustomLoggerFatalExitsWithBlockedAsyncSink$")
	cmd.Env = append(os.Environ(), childEnv+"="+dir)
	cmd.ExtraFiles = []*os.File{readyWrite}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = readyWrite.Close()
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	ready := make(chan error, 1)
	go func() {
		var marker [1]byte
		_, err := io.ReadFull(readyRead, marker[:])
		ready <- err
	}()
	if err := <-ready; err != nil {
		cancel()
		<-finished
		t.Fatalf("Fatal child did not reach the blocked sink: %v\n%s", err, output.Bytes())
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err = <-finished:
	case <-timer.C:
		cancel()
		err = <-finished
		t.Fatalf("Fatal did not exit within 5 seconds after readiness: %v\n%s", err, output.Bytes())
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 255 {
		t.Fatalf("Fatal did not exit with status 255: %v (context: %v)\n%s", err, ctx.Err(), output.Bytes())
	}
	data, err := os.ReadFile(filepath.Join(dir, "fatal.log"))
	if err != nil || !bytes.Contains(data, []byte("fatal-with-blocked-async-sink")) {
		t.Fatalf("Fatal file lost the record: %v, %q", err, data)
	}
}

type closeCountingSink struct {
	mu         sync.Mutex
	writes     [][]byte
	closeCount int
}

func (s *closeCountingSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (s *closeCountingSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeCount++
	return nil
}

func (s *closeCountingSink) snapshot() ([][]byte, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.writes...), s.closeCount
}

func TestAsyncLogWriterWritesSynchronouslyAfterDrain(t *testing.T) {
	t.Parallel()
	sink := &closeCountingSink{}
	writer := newAsyncLogWriter(sink, 64, "")
	if _, err := writer.Write([]byte("queued")); err != nil {
		t.Fatal(err)
	}
	writer.Drain()
	if _, err := writer.Write([]byte("synchronous")); err != nil {
		t.Fatal(err)
	}

	writes, _ := sink.snapshot()
	if len(writes) != 2 || string(writes[0]) != "queued" || string(writes[1]) != "synchronous" {
		t.Fatalf("unexpected writes after drain: %q", writes)
	}
}

func TestAsyncLogWriterDrainDoesNotCloseSink(t *testing.T) {
	t.Parallel()
	sink := &closeCountingSink{}
	writer := newAsyncLogWriter(sink, 64, "")
	writer.Drain()
	if _, err := writer.Write([]byte("still-open")); err != nil {
		t.Fatal(err)
	}

	writes, closeCount := sink.snapshot()
	if closeCount != 0 {
		t.Fatalf("Drain closed sink %d times", closeCount)
	}
	if len(writes) != 1 || string(writes[0]) != "still-open" {
		t.Fatalf("sink unusable after Drain: %q", writes)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAsyncLogWriterCloseAndDrainAreIdempotent(t *testing.T) {
	t.Parallel()
	sink := &closeCountingSink{}
	writer := newAsyncLogWriter(sink, 64, "")

	const calls = 16
	errs := make(chan error, calls)
	var callsDone sync.WaitGroup
	callsDone.Add(calls)
	for i := 0; i < calls; i++ {
		i := i
		go func() {
			defer callsDone.Done()
			if i%2 == 0 {
				writer.Drain()
				return
			}
			errs <- writer.Close()
		}()
	}
	callsDone.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	writer.Drain()

	_, closeCount := sink.snapshot()
	if closeCount != 1 {
		t.Fatalf("sink closed %d times, want 1", closeCount)
	}
}

type gatedLogSink struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu     sync.Mutex
	writes [][]byte
}

func (s *gatedLogSink) Write(p []byte) (int, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (s *gatedLogSink) snapshot() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.writes...)
}

func TestAsyncLogWriterDrainExcludesProducers(t *testing.T) {
	t.Parallel()
	sink := &gatedLogSink{entered: make(chan struct{}), release: make(chan struct{})}
	writer := newAsyncLogWriter(sink, 64, "")
	if _, err := writer.Write([]byte("queued")); err != nil {
		t.Fatal(err)
	}
	<-sink.entered

	drainDone := make(chan struct{})
	go func() { writer.Drain(); close(drainDone) }()

	// A pending writer prevents new readers from acquiring RWMutex. Detect that
	// barrier directly instead of inferring scheduling order from a sleep.
	deadline := time.After(2 * time.Second)
	for {
		if !writer.mu.TryRLock() {
			break
		}
		writer.mu.RUnlock()
		select {
		case <-deadline:
			close(sink.release)
			t.Fatal("Drain did not reach the producer barrier")
		default:
			runtime.Gosched()
		}
	}

	producerStarted := make(chan struct{})
	producerDone := make(chan error, 1)
	go func() {
		close(producerStarted)
		_, err := writer.Write([]byte("after-drain"))
		producerDone <- err
	}()
	<-producerStarted
	select {
	case err := <-producerDone:
		close(sink.release)
		t.Fatalf("producer crossed Drain barrier early: %v", err)
	default:
	}

	close(sink.release)
	<-drainDone
	if err := <-producerDone; err != nil {
		t.Fatal(err)
	}
	writes := sink.snapshot()
	if len(writes) != 2 || string(writes[0]) != "queued" || string(writes[1]) != "after-drain" {
		t.Fatalf("unexpected writes across Drain barrier: %q", writes)
	}
}

type dropRecorder struct {
	metrics.DummyMetrics
	mu   sync.Mutex
	seen map[string]int64
}

func (d *dropRecorder) StoreInt64(key string, value int64, _ metrics.MetricTypeName, _ ...metrics.MetricTag) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen[key] += value
	return nil
}

type blockedLogSink struct {
	entered, release chan struct{}
	once             sync.Once
}

func (s *blockedLogSink) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return len(p), nil
}

func TestAsyncCustomLoggerReportsRingOverflow(t *testing.T) {
	t.Parallel()
	rec := &dropRecorder{seen: map[string]int64{}}
	logger := &CustomLogger{}
	names := []string{metricsNameNumDroppedInfoLogs, metricsNameNumDroppedWarningLogs, metricsNameNumDroppedErrorLogs}
	for _, name := range names {
		writer := overflowedWriter(t, name)
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		logger.asyncWriters = append(logger.asyncWriters, writer)
	}
	logger.reportDroppedLogs(rec)
	for _, name := range names {
		const want = 8 // 12 writes entered the 4-slot ring while its sink was blocked.
		if got := rec.seen[name]; got != want {
			t.Errorf("%s reports %d drops, want %d", name, got, want)
		}
	}
	clearRecorder := &dropRecorder{seen: map[string]int64{}}
	logger.reportDroppedLogs(clearRecorder)
	if len(clearRecorder.seen) != 0 {
		t.Fatalf("published the same drops twice: %v", clearRecorder.seen)
	}
}

func overflowedWriter(t *testing.T, name string) *asyncLogWriter {
	t.Helper()
	sink := &blockedLogSink{entered: make(chan struct{}), release: make(chan struct{})}
	writer := newAsyncLogWriter(sink, 4, name)
	_, _ = writer.Write([]byte("first"))
	select {
	case <-sink.entered:
	case <-time.After(2 * time.Second):
		close(sink.release)
		t.Fatal("sink not entered")
	}
	for i := 0; i < 12; i++ {
		_, _ = writer.Write([]byte("overflow"))
	}
	close(sink.release)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for atomic.LoadInt64(writer.dropped) == 0 {
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("diode did not record overflow")
		}
	}
	return writer
}

type reentrantDropEmitter struct {
	metrics.DummyMetrics
	entered, proceed chan struct{}
}

func (e reentrantDropEmitter) StoreInt64(string, int64, metrics.MetricTypeName, ...metrics.MetricTag) error {
	close(e.entered)
	<-e.proceed
	klog.Error("metric emitter reentered klog")
	return nil
}

type fatalEntryWriter struct {
	io.Writer
	proceed chan struct{}
	once    sync.Once
}

func (w *fatalEntryWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.proceed) })
	return w.Writer.Write(p)
}

func TestCustomLoggerFatalDoesNotWaitForMetrics(t *testing.T) {
	t.Parallel()
	const childEnv = "KATALYST_LOGGER_METRICS_FATAL_DIR"
	if dir := os.Getenv(childEnv); dir != "" {
		testAsyncLogFlags(t)
		klog.SetOutput(io.Discard)
		writer := overflowedWriter(t, metricsNameNumDroppedInfoLogs)
		logger := &CustomLogger{asyncWriters: []*asyncLogWriter{writer}, reportStop: make(chan struct{})}
		emitter := reentrantDropEmitter{entered: make(chan struct{}), proceed: make(chan struct{})}
		go logger.reportDroppedLogs(emitter)
		<-emitter.entered
		sink, err := os.Create(filepath.Join(dir, defaultFatalLogFileName))
		if err != nil {
			t.Fatal(err)
		}
		klog.SetOutputBySeverity("INFO", writer)
		klog.SetOutputBySeverity("FATAL", &fatalEntryWriter{
			Writer:  &fatalLogWriter{logger: logger, sink: sink},
			proceed: emitter.proceed,
		})
		klog.Fatal("fatal-with-reentrant-emitter")
		return
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCustomLoggerFatalDoesNotWaitForMetrics$")
	cmd.Env = append(os.Environ(), childEnv+"="+dir)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 255 {
		t.Fatalf("expected Fatal exit 255, got %v (watchdog: %v)\n%s", err, ctx.Err(), output)
	}
	data, err := os.ReadFile(filepath.Join(dir, defaultFatalLogFileName))
	if err != nil || !bytes.Contains(data, []byte("fatal-with-reentrant-emitter")) {
		t.Fatalf("Fatal did not reach its file: %v", err)
	}
}

func TestCustomLoggerShutdownDoesNotWaitForMetrics(t *testing.T) {
	t.Parallel()
	if !runIsolatedLoggerTest(t) {
		return
	}
	writer := overflowedWriter(t, metricsNameNumDroppedInfoLogs)
	logger := &CustomLogger{asyncWriters: []*asyncLogWriter{writer}, reportStop: make(chan struct{})}
	emitter := reentrantDropEmitter{entered: make(chan struct{}), proceed: make(chan struct{})}
	reportDone := make(chan struct{})
	go func() { logger.reportDroppedLogs(emitter); close(reportDone) }()
	<-emitter.entered
	done := make(chan struct{})
	go func() { logger.Shutdown(); close(done) }()
	select {
	case <-done:
		close(emitter.proceed)
		<-reportDone
	case <-time.After(2 * time.Second):
		close(emitter.proceed)
		t.Fatal("Shutdown waited for metrics publication")
	}
}

func TestAsyncLoggerRejectsUnusableDestinations(t *testing.T) {
	t.Parallel()
	if !runIsolatedLoggerTest(t) {
		return
	}
	testAsyncLogFlags(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, defaultFatalLogFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, dir} {
		logger, err := NewCustomLogger(testLoggerContext(), path, 10, 0, 1, 16)
		if err == nil {
			logger.Shutdown()
			t.Errorf("accepted unusable destination %q", path)
		}
	}
}

func TestAsyncLoggerShutdownDoesNotReopenFiles(t *testing.T) {
	t.Parallel()
	if !runIsolatedLoggerTest(t) {
		return
	}
	testAsyncLogFlags(t)
	dir := t.TempDir()
	logger := mustNewCustomLogger(t, dir, 16)
	logger.Shutdown()
	if err := os.Remove(filepath.Join(dir, defaultInfoLogFileName)); err != nil {
		t.Fatal(err)
	}
	klog.Info("late log after shutdown")
	if _, err := os.Stat(filepath.Join(dir, defaultInfoLogFileName)); !os.IsNotExist(err) {
		t.Fatalf("late log reopened the file: %v", err)
	}
}
