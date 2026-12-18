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

package metrics

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/kubewharf/katalyst-core/pkg/config/generic"
)

func newDeltaEmitterTest(t *testing.T, path PrometheusMetricPathName, ttl time.Duration) (*openTelemetryPrometheusMetricsEmitter, *http.ServeMux) {
	t.Helper()
	conf := generic.NewMetricsConfiguration()
	conf.EmitterPrometheusGCTimeout = ttl
	mux := http.NewServeMux()
	emitter, err := NewOpenTelemetryPrometheusMetricsEmitter(conf, path, mux)
	if err != nil {
		t.Fatal(err)
	}
	p := emitter.(*openTelemetryPrometheusMetricsEmitter)
	t.Cleanup(func() {
		_ = p.provider.Shutdown(context.Background())
	})
	return p, mux
}

func deltaScrapeTest(mux *http.ServeMux, path PrometheusMetricPathName) (string, error) {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, string(path), nil))
	if rec.Code != http.StatusOK {
		return "", fmt.Errorf("HTTP status %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String(), nil
}

func TestDeltaEmitterAllPaths(t *testing.T) {
	t.Parallel()
	for _, path := range []PrometheusMetricPathName{PrometheusMetricPathNameDefault, PrometheusMetricPathNameCustomMetric, "/other"} {
		t.Run(string(path), func(t *testing.T) {
			t.Parallel()
			p, mux := newDeltaEmitterTest(t, path, time.Minute)
			for i := 0; i < 10000; i++ {
				if err := p.StoreFloat64("usage", float64(i), MetricTypeNameRaw,
					MetricTag{Key: "node", Val: "same"}, MetricTag{Key: "timestamp", Val: strconv.Itoa(i)}); err != nil {
					t.Fatal(err)
				}
			}
			for _, kind := range []MetricTypeName{MetricTypeNameCount, MetricTypeNameUpDownCount} {
				for i := 0; i < 2; i++ {
					if err := p.StoreInt64(string(kind)+"_int", 2, kind); err != nil {
						t.Fatal(err)
					}
					if err := p.StoreFloat64(string(kind)+"_float", 1.5, kind); err != nil {
						t.Fatal(err)
					}
				}
			}
			for scrape := 0; scrape < 3; scrape++ {
				body, err := deltaScrapeTest(mux, path)
				if err != nil {
					t.Fatal(err)
				}
				want := 0
				if scrape == 0 {
					want = 10000
					if !strings.Contains(body, `usage{node="same",timestamp="9999"} 9999`) {
						t.Fatal("timestamp/value changed")
					}
				}
				if n := strings.Count(body, "\nusage{"); n != want {
					t.Fatalf("scrape %d: %d retained points, want %d", scrape, n, want)
				}
				for _, want := range []string{"count_int 4", "count_float 3", "up_down_count_int 4", "up_down_count_float 3"} {
					if !strings.Contains(body, "\n"+want+"\n") {
						t.Fatal("counter changed:", body)
					}
				}
			}
			if err := p.StoreInt64("next", 7, MetricTypeNameRaw); err != nil {
				t.Fatal(err)
			}
			body, err := deltaScrapeTest(mux, path)
			if err != nil || !strings.Contains(body, "\nnext 7\n") {
				t.Fatalf("new observations: %s / %v", body, err)
			}
		})
	}
}

func TestDeltaEmitterIntegerPrecision(t *testing.T) {
	t.Parallel()
	p, _ := newDeltaEmitterTest(t, PrometheusMetricPathNameDefault, time.Minute)
	if err := p.StoreInt64("exact", 1<<53+1, MetricTypeNameRaw); err != nil {
		t.Fatal(err)
	}
	scopes, err := p.producer.Produce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range scopes {
		for _, m := range scope.Metrics {
			if m.Name == "exact" {
				g, ok := m.Data.(metricdata.Gauge[int64])
				if !ok || len(g.DataPoints) != 1 || g.DataPoints[0].Value != 1<<53+1 {
					t.Fatalf("integer precision changed: %+v", m)
				}
				return
			}
		}
	}
	t.Fatal("no integer gauge")
}

func TestDeltaEmitterIdleCleanup(t *testing.T) {
	t.Parallel()
	p, mux := newDeltaEmitterTest(t, PrometheusMetricPathNameDefault, time.Minute)
	if err := p.StoreInt64("raw", 3, MetricTypeNameRaw); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.producer.Produce(canceled); err == nil {
		t.Fatal("canceled collection accepted")
	}
	if err := p.StoreInt64("count", 2, MetricTypeNameCount); err != nil {
		t.Fatal(err)
	}
	// An active reader must not lose pending values to fallback cleanup.
	if err := p.producer.collectIfIdle(context.Background(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	body, err := deltaScrapeTest(mux, PrometheusMetricPathNameDefault)
	if err != nil || !strings.Contains(body, "\nraw 3\n") {
		t.Fatalf("active fallback discarded data: %s / %v", body, err)
	}
	if err := p.StoreInt64("raw", 5, MetricTypeNameRaw); err != nil {
		t.Fatal(err)
	}
	if err := p.producer.collectIfIdle(context.Background(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	body, err = deltaScrapeTest(mux, PrometheusMetricPathNameDefault)
	if err != nil || strings.Contains(body, "\nraw ") || !strings.Contains(body, "\ncount 2\n") {
		t.Fatalf("idle cleanup changed counters or retained Gauge: %s / %v", body, err)
	}
}

func TestDeltaEmitterConcurrentScrapes(t *testing.T) {
	t.Parallel()
	p, mux := newDeltaEmitterTest(t, PrometheusMetricPathNameCustomMetric, time.Minute)
	var wg sync.WaitGroup
	var points atomic.Int64
	errors := make(chan error, 6)
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if err := p.StoreFloat64("usage", float64(i), MetricTypeNameRaw,
					MetricTag{Key: "worker", Val: strconv.Itoa(worker)}, MetricTag{Key: "timestamp", Val: strconv.Itoa(i)}); err != nil {
					errors <- err
					return
				}
			}
		}(worker)
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				body, err := deltaScrapeTest(mux, PrometheusMetricPathNameCustomMetric)
				if err != nil {
					errors <- err
					return
				}
				points.Add(int64(strings.Count(body, "\nusage{")))
			}
		}()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}
	body, err := deltaScrapeTest(mux, PrometheusMetricPathNameCustomMetric)
	if err != nil {
		t.Fatal(err)
	}
	points.Add(int64(strings.Count(body, "\nusage{")))
	if points.Load() != 400 {
		t.Fatalf("concurrent scrapes lost/duplicated observations: %d", points.Load())
	}
}

func TestDeltaEmitterRequiresPositiveTimeout(t *testing.T) {
	t.Parallel()
	for _, timeout := range []time.Duration{0, -time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			t.Parallel()
			conf := generic.NewMetricsConfiguration()
			conf.EmitterPrometheusGCTimeout = timeout
			mux := http.NewServeMux()
			if _, err := NewOpenTelemetryPrometheusMetricsEmitter(conf, PrometheusMetricPathNameDefault, mux); err == nil {
				t.Fatal("invalid GC timeout accepted")
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if rec.Code != http.StatusNotFound {
				t.Fatal("failed construction registered handler")
			}
		})
	}
}

func TestDeltaEmitterNilConfiguration(t *testing.T) {
	t.Parallel()
	emitter, err := NewOpenTelemetryPrometheusMetricsEmitter(nil, PrometheusMetricPathNameDefault, http.NewServeMux())
	if err != nil {
		t.Fatal(err)
	}
	p := emitter.(*openTelemetryPrometheusMetricsEmitter)
	t.Cleanup(func() { _ = p.provider.Shutdown(context.Background()) })
	if p.gcTimeout != generic.NewMetricsConfiguration().EmitterPrometheusGCTimeout {
		t.Fatal("default GC timeout not used")
	}
}

func TestDeltaEmitterRunAndShutdown(t *testing.T) {
	t.Parallel()
	p, _ := newDeltaEmitterTest(t, PrometheusMetricPathNameDefault, 10*time.Millisecond)
	if err := p.StoreInt64("raw", 1, MetricTypeNameRaw); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	initial := p.producer.lastCollection
	p.Run(ctx)
	p.Run(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.producer.mu.Lock()
		collected := p.producer.lastCollection
		p.producer.mu.Unlock()
		if collected.After(initial) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fallback did not run")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	for {
		var rm metricdata.ResourceMetrics
		err := p.producer.reader.Collect(context.Background(), &rm)
		if err == sdkmetric.ErrReaderShutdown {
			if _, err := p.producer.Produce(context.Background()); err != sdkmetric.ErrReaderShutdown {
				t.Fatalf("producer after shutdown: %v", err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("reader did not shut down")
		}
		time.Sleep(time.Millisecond)
	}
}
