// Copyright 2026 The Prometheus Authors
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

package listener

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/promslog"

	"github.com/prometheus/statsd_exporter/pkg/event"
	"github.com/prometheus/statsd_exporter/pkg/line"
)

type packetHandler interface {
	HandlePacket(packet []byte)
	SetEventHandler(eh event.EventHandler)
}

func TestHandlePacketLinesReceived(t *testing.T) {
	scenarios := []struct {
		name  string
		in    string
		lines float64
	}{
		{name: "single line", in: "foo:1|c", lines: 1},
		{name: "single line with trailing newline", in: "foo:1|c\n", lines: 1},
		{name: "multiple lines", in: "foo:1|c\nbar:2|c", lines: 2},
		{name: "multiple lines with trailing newline", in: "foo:1|c\nbar:2|c\n", lines: 2},
	}

	for _, s := range scenarios {
		newHandlers := map[string]func(linesReceived prometheus.Counter) packetHandler{
			"udp": func(linesReceived prometheus.Counter) packetHandler {
				return &StatsDUDPListener{
					Logger:          promslog.NewNopLogger(),
					LineParser:      line.NewParser(),
					LinesReceived:   linesReceived,
					SampleErrors:    *prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sample_errors"}, []string{"reason"}),
					SamplesReceived: prometheus.NewCounter(prometheus.CounterOpts{Name: "samples_received"}),
					TagErrors:       prometheus.NewCounter(prometheus.CounterOpts{Name: "tag_errors"}),
					TagsReceived:    prometheus.NewCounter(prometheus.CounterOpts{Name: "tags_received"}),
				}
			},
			"unixgram": func(linesReceived prometheus.Counter) packetHandler {
				return &StatsDUnixgramListener{
					Logger:          promslog.NewNopLogger(),
					LineParser:      line.NewParser(),
					UnixgramPackets: prometheus.NewCounter(prometheus.CounterOpts{Name: "unixgram_packets"}),
					LinesReceived:   linesReceived,
					SampleErrors:    *prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sample_errors"}, []string{"reason"}),
					SamplesReceived: prometheus.NewCounter(prometheus.CounterOpts{Name: "samples_received"}),
					TagErrors:       prometheus.NewCounter(prometheus.CounterOpts{Name: "tag_errors"}),
					TagsReceived:    prometheus.NewCounter(prometheus.CounterOpts{Name: "tags_received"}),
				}
			},
		}

		for proto, newHandler := range newHandlers {
			t.Run(proto+"/"+s.name, func(t *testing.T) {
				linesReceived := prometheus.NewCounter(prometheus.CounterOpts{Name: "lines_received"})
				h := newHandler(linesReceived)
				events := make(chan event.Events, 32)
				h.SetEventHandler(&event.UnbufferedEventHandler{C: events})

				h.HandlePacket([]byte(s.in))

				m := &dto.Metric{}
				if err := linesReceived.Write(m); err != nil {
					t.Fatalf("failed to read counter: %v", err)
				}
				if got := m.GetCounter().GetValue(); got != s.lines {
					t.Errorf("expected %v lines received, got %v", s.lines, got)
				}
			})
		}
	}
}
