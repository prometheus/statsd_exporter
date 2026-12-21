// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promslog"

	"github.com/prometheus/statsd_exporter/pkg/event"
	"github.com/prometheus/statsd_exporter/pkg/line"
)

type fakeMetricsClearer struct {
	cleared int
	called  int
	err     error
}

func (f *fakeMetricsClearer) ClearMetrics(_ context.Context) (int, error) {
	f.called++
	return f.cleared, f.err
}

func TestClearMetricsHandler(t *testing.T) {
	clearer := &fakeMetricsClearer{cleared: 3}
	handler := clearMetricsHandler(clearer, promslog.NewNopLogger())

	request := httptest.NewRequest(http.MethodPost, "/-/clear", nil)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if clearer.called != 1 {
		t.Fatalf("expected clearer to be called once, got %d", clearer.called)
	}
	if body := response.Body.String(); !strings.Contains(body, "Cleared 3 metric series") {
		t.Fatalf("unexpected response body: %q", body)
	}
}

func TestClearMetricsHandlerError(t *testing.T) {
	clearer := &fakeMetricsClearer{err: errors.New("clear failed")}
	handler := clearMetricsHandler(clearer, promslog.NewNopLogger())

	request := httptest.NewRequest(http.MethodPost, "/-/clear", nil)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status %d, got %d", http.StatusServiceUnavailable, response.Code)
	}
	if body := response.Body.String(); !strings.Contains(body, "clear failed") {
		t.Fatalf("unexpected response body: %q", body)
	}
}

func TestClearMetricsHandlerMethods(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodPost} {
		clearer := &fakeMetricsClearer{}
		response := httptest.NewRecorder()
		clearMetricsHandler(clearer, promslog.NewNopLogger()).ServeHTTP(response, httptest.NewRequest(method, "/-/clear", nil))

		if response.Code != http.StatusOK || clearer.called != 1 {
			t.Fatalf("%s: expected status %d and one clear, got %d and %d", method, http.StatusOK, response.Code, clearer.called)
		}
	}

	clearer := &fakeMetricsClearer{}
	response := httptest.NewRecorder()
	clearMetricsHandler(clearer, promslog.NewNopLogger()).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/-/clear", nil))

	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected status %d, got %d", http.StatusMethodNotAllowed, response.Code)
	}
	if allow := response.Header().Get("Allow"); allow != "PUT, POST" {
		t.Fatalf("unexpected Allow header: %q", allow)
	}
	if clearer.called != 0 {
		t.Fatalf("expected clearer not to be called, got %d", clearer.called)
	}
}

var (
	testSamplesReceived = prometheus.NewCounter(prometheus.CounterOpts{Name: "test_samples_total"})
	testSampleErrors    = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_sample_errors_total"}, []string{"reason"})
	testTagsReceived    = prometheus.NewCounter(prometheus.CounterOpts{Name: "test_tags_total"})
	testTagErrors       = prometheus.NewCounter(prometheus.CounterOpts{Name: "test_tag_errors_total"})
)

func parseLine(p *line.Parser, logger *slog.Logger, l string) event.Events {
	return p.LineToEvents(l, *testSampleErrors, testSamplesReceived, testTagErrors, testTagsReceived, logger)
}

// syncBuffer lets concurrent goroutines share a log destination.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func textLogger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}

func TestMalformedLogLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		logger := withMalformedLogLimit(textLogger(&buf, slog.LevelInfo), 3)
		p := line.NewParser()
		p.EnableDogstatsdParsing()

		warnings := func() int { return strings.Count(buf.String(), "level=WARN") }

		for range 10 {
			parseLine(p, logger, "no colon here")
		}
		if got := warnings(); got != 3 {
			t.Fatalf("got %d warnings in the first burst, want 3", got)
		}
		if !strings.Contains(buf.String(), `example="no colon here"`) {
			t.Errorf("warning has no example:\n%s", buf.String())
		}

		// One token comes back every 20 seconds.
		time.Sleep(20 * time.Second)
		for range 10 {
			parseLine(p, logger, "m:abc|c")
		}
		if got := warnings(); got != 4 {
			t.Fatalf("got %d warnings after 20s, want 4", got)
		}

		// Not quite enough time for another one.
		time.Sleep(19 * time.Second)
		parseLine(p, logger, "m:abc|c")
		if got := warnings(); got != 4 {
			t.Fatalf("got %d warnings after 39s, want 4", got)
		}

		// A full minute refills the whole burst, and no more than that.
		time.Sleep(time.Minute)
		for range 10 {
			parseLine(p, logger, "m:1|c|#novalue")
		}
		if got := warnings(); got != 7 {
			t.Fatalf("got %d warnings after a minute, want 7", got)
		}
	})
}

func TestMalformedLogOneRecordPerLine(t *testing.T) {
	var buf bytes.Buffer
	logger := withMalformedLogLimit(textLogger(&buf, slog.LevelDebug), 2)
	p := line.NewParser()

	for range 5 {
		parseLine(p, logger, "no colon here")
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d records for 5 bad lines, want exactly 5:\n%s", len(lines), buf.String())
	}
	for i, l := range lines {
		want := "level=DEBUG"
		if i < 2 {
			want = "level=WARN"
		}
		if !strings.Contains(l, want) {
			t.Errorf("record %d: want %s, got %s", i, want, l)
		}
	}
}

func TestMalformedLogInfoLevel(t *testing.T) {
	var plain bytes.Buffer
	p := line.NewParser()
	parseLine(p, textLogger(&plain, slog.LevelInfo), "no colon here")
	if plain.Len() != 0 {
		t.Errorf("plain info logger logged:\n%s", plain.String())
	}

	var buf bytes.Buffer
	logger := withMalformedLogLimit(textLogger(&buf, slog.LevelInfo), 5)
	if logger.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("wrapped info logger must keep debug disabled")
	}
	if !logger.Enabled(context.Background(), line.LevelMalformed) {
		t.Error("budget is available, so LevelMalformed should be enabled")
	}
	for range 20 {
		parseLine(p, logger, "no colon here")
	}
	if got := strings.Count(buf.String(), "level=WARN"); got != 5 {
		t.Errorf("got %d warnings, want 5:\n%s", got, buf.String())
	}
	if strings.Contains(buf.String(), "level=DEBUG") {
		t.Errorf("throttled records leaked at info level:\n%s", buf.String())
	}
	if logger.Enabled(context.Background(), line.LevelMalformed) {
		t.Error("budget is used up, LevelMalformed should be disabled at info level")
	}
}

func TestMalformedLogRespectsLogLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := withMalformedLogLimit(textLogger(&buf, slog.LevelError), 5)
	parseLine(line.NewParser(), logger, "no colon here")
	if buf.Len() != 0 {
		t.Errorf("warning logged at error level:\n%s", buf.String())
	}
}

func TestMalformedLogDisabled(t *testing.T) {
	logger := textLogger(io.Discard, slog.LevelInfo)
	for _, n := range []int{0, -1} {
		if got := withMalformedLogLimit(logger, n); got != logger {
			t.Errorf("n=%d: logger should be returned unwrapped", n)
		}
	}
}

func TestMalformedLogRecoverableInputStillEmits(t *testing.T) {
	var buf bytes.Buffer
	logger := withMalformedLogLimit(textLogger(&buf, slog.LevelInfo), 5)

	events := parseLine(line.NewParser(), logger, "m:1|c|@oops")
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, `msg="Invalid sampling factor"`) {
		t.Errorf("expected a sampling factor warning, got:\n%s", out)
	}
}

func TestMalformedLogHandlersShareLimiter(t *testing.T) {
	var buf bytes.Buffer
	logger := withMalformedLogLimit(textLogger(&buf, slog.LevelInfo), 2)
	derived := logger.With("component", "a").WithGroup("g")
	p := line.NewParser()

	for range 5 {
		parseLine(p, logger, "no colon here")
		parseLine(p, derived, "no colon here")
	}
	if got := strings.Count(buf.String(), "level=WARN"); got != 2 {
		t.Errorf("got %d warnings across derived loggers, want 2:\n%s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "component=a") {
		t.Errorf("derived attributes missing:\n%s", buf.String())
	}
}

func TestMalformedLogConcurrent(t *testing.T) {
	var buf syncBuffer
	logger := withMalformedLogLimit(textLogger(&buf, slog.LevelInfo), 50)
	p := line.NewParser()
	p.EnableDogstatsdParsing()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				parseLine(p, logger, "no colon here")
				parseLine(p, logger.With("g", g), "m:1|c|#novalue")
				if i%50 == 0 {
					logger.Enabled(context.Background(), line.LevelMalformed)
				}
			}
		}()
	}
	wg.Wait()

	// The burst is 50. A slow run can earn a token or two back, but nowhere
	// near the 3200 bad lines that were sent.
	if got := strings.Count(buf.String(), "level=WARN"); got < 50 || got > 55 {
		t.Errorf("got %d warnings, want about 50", got)
	}
}

func TestMalformedLogNoAllocsWhenThrottled(t *testing.T) {
	logger := withMalformedLogLimit(textLogger(io.Discard, slog.LevelInfo), 1)
	p := line.NewParser()
	// Use up the budget.
	parseLine(p, logger, "no colon here")
	if logger.Enabled(context.Background(), line.LevelMalformed) {
		t.Fatal("budget should be used up")
	}

	var sink atomic.Int64
	allocs := testing.AllocsPerRun(100, func() {
		if logger.Enabled(context.Background(), line.LevelMalformed) {
			sink.Add(1)
		}
		logger.LogAttrs(context.Background(), line.LevelMalformed, "bad line", slog.String("example", "x"))
	})
	if allocs != 0 {
		t.Errorf("got %v allocs on the throttled path, want 0", allocs)
	}
}
