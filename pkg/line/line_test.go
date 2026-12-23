// Copyright 2020 The Prometheus Authors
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

package line

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/promslog"

	"github.com/prometheus/statsd_exporter/pkg/event"
)

var (
	nopSamplesReceived = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "statsd_exporter_samples_total",
			Help: "The total number of StatsD samples received.",
		},
	)
	nopSampleErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "statsd_exporter_sample_errors_total",
			Help: "The total number of errors parsing StatsD samples.",
		},
		[]string{"reason"},
	)
	nopTagsReceived = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "statsd_exporter_tags_total",
			Help: "The total number of DogStatsD tags processed.",
		},
	)
	nopTagErrors = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "statsd_exporter_tag_errors_total",
			Help: "The number of errors parsing DogStatsD tags.",
		},
	)
	nopLogger = promslog.NewNopLogger()
)

func TestLineToEvents(t *testing.T) {
	type testCase struct {
		in  string
		out event.Events
	}

	testCases := map[string]testCase{
		"empty": {},
		"simple counter": {
			in: "foo:2|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      2,
					CLabels:     map[string]string{},
				},
			},
		},
		"simple gauge": {
			in: "foo:3|g",
			out: event.Events{
				&event.GaugeEvent{
					GMetricName: "foo",
					GValue:      3,
					GLabels:     map[string]string{},
				},
			},
		},
		"gauge with sampling": {
			in: "foo:3|g|@0.2",
			out: event.Events{
				&event.GaugeEvent{
					GMetricName: "foo",
					GValue:      3,
					GLabels:     map[string]string{},
				},
			},
		},
		"gauge decrement": {
			in: "foo:-10|g",
			out: event.Events{
				&event.GaugeEvent{
					GMetricName: "foo",
					GValue:      -10,
					GRelative:   true,
					GLabels:     map[string]string{},
				},
			},
		},
		"simple timer": {
			in: "foo:200|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.2,
					OLabels:     map[string]string{},
				},
			},
		},
		"simple histogram": {
			in: "foo:200|h",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      200,
					OLabels:     map[string]string{},
				},
			},
		},
		"simple distribution": {
			in: "foo:200|d",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      200,
					OLabels:     map[string]string{},
				},
			},
		},
		"distribution with sampling": {
			in: "foo:0.01|d|@0.2|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"librato tag extension": {
			in: "foo#tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"librato tag extension with tag keys unsupported by prometheus": {
			in: "foo#09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"influxdb tag extension": {
			in: "foo,tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension": {
			in: "foo.[tag1=bar,tag2=baz]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at end of name": {
			in: "foo.test[tag1=bar,tag2=baz]:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at beginning of name": {
			in: "[tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, no tags": {
			in: "foo.[]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, non-kv tags": {
			in: "foo.[tag1,tag2]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing closing bracket": {
			in: "[tag1=bar,tag2=bazfoo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar,tag2=bazfoo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing opening bracket": {
			in: "tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "tag1=bar,tag2=baz]foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"influxdb tag extension with tag keys unsupported by prometheus": {
			in: "foo,09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension": {
			in: "foo:100|c|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with # in all keys (as sent by datadog php client)": {
			in: "foo:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with tag keys unsupported by prometheus": {
			in: "foo:100|c|#09digits:0,tag.with.dots:1",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension with valueless tags: ignored": {
			in: "foo:100|c|#tag_without_a_value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags (edge case)": {
			in: "foo:100|c|#tag_without_a_value,tag:value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with empty tags (edge case)": {
			in: "foo:100|c|#tag:value,,",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with sampling": {
			in: "foo:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"librato/dogstatsd mixed tag styles without sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"signalfx/dogstatsd mixed tag styles without sampling": {
			in:  "foo[tag1=foo,tag3=bing]:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"influxdb/dogstatsd mixed tag styles without sampling": {
			in:  "foo,tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"mixed tag styles with sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"histogram with sampling": {
			in: "foo:0.01|h|@0.2|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with multiple colons": {
			in: "foo:100|c|@0.1|#tag1:foo:bar",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "foo:bar"},
				},
			},
		},
		"datadog tag extension with invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag:\xc3\x28invalid",
		},
		"datadog tag extension with both valid and invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag1:valid,tag2:\xc3\x28invalid",
		},
		"datadog timings with extended aggregation values": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog timings with extended aggregation values without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values and sampling but without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values, sampling, and tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog histogram with extended aggregation values and tags": {
			in: "foo_histogram:0.5:120:3000:10:20000:0.01|h|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog distribution with extended aggregation values": {
			in: "foo_distribution:0.5:120:3000:10:20000:0.01|d|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog counter with invalid extended aggregation values": {
			in: "foo_counter:0.5:120:3000:10:20000:0.01|c|#tag1:bar,tag2:baz",
		},
		"datadog gauge with invalid extended aggregation values": {
			in: "foo_gauge:0.5:120:3000:10:20000:0.01|g|#tag1:bar,tag2:baz",
		},
		"datadog timing with extended aggregation values and invalid signalfx tags": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"SignalFX counter with invalid Datadog style extended aggregation values": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags counter with invalid Datadog style extended aggregation values": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and histogram type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"timings with sampling factor": {
			in: "foo.timing:0.5|ms|@0.1",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo.timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
			},
		},
		"bad line": {
			in: "foo",
		},
		"bad component": {
			in: "foo:1",
		},
		"bad value": {
			in: "foo:1o|c",
		},
		"illegal sampling factor": {
			in: "foo:1|c|@bar",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1,
					CLabels:     map[string]string{},
				},
			},
		},
		"zero sampling factor": {
			in: "foo:2|c|@0",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      2,
					CLabels:     map[string]string{},
				},
			},
		},
		"illegal stat type": {
			in: "foo:2|t",
		},
		"empty metric name": {
			in: ":100|ms",
		},
		"empty component": {
			in: "foo:1|c|",
		},
		"invalid utf8": {
			in: "invalid\xc3\x28utf8:1|c",
		},
		"ms timer with conversion to seconds": {
			in: "foo:200|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      0.2,
					OLabels:     map[string]string{},
				},
			},
		},
		"histogram with no unit conversion": {
			in: "foo:200|h",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      200,
					OLabels:     map[string]string{},
				},
			},
		},
		"distribution with no unit conversion": {
			in: "foo:200|d",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      200,
					OLabels:     map[string]string{},
				},
			},
		},
		"invalid event split over lines part 1": {
			in: "karafka.consumer.consume.cpu_idle_second:  0.111090  -0.055903  -0.195390 (  2.419002)",
		},
		"invalid event split over lines part 2": {
			in: "|h|#consumer:Kafka::SharedConfigurationConsumer,topic:shared_configuration_update,partition:1,consumer_group:tc_rc_us",
		},
		"dogstatsd container ID extension": {
			in: "foo:100|c|#tag1:value|c:container123",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "value", "container_id": "container123"},
				},
			},
		},
		"dogstatsd container ID without tags (counter)": {
			in: "foo:100|c|c:container123",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"container_id": "container123"},
				},
			},
		},
		"dogstatsd container ID without tags (gauge)": {
			in: "foo:50|g|c:gauge_container",
			out: event.Events{
				&event.GaugeEvent{
					GMetricName: "foo",
					GValue:      50,
					GLabels:     map[string]string{"container_id": "gauge_container"},
				},
			},
		},
		"dogstatsd container ID without tags (timer)": {
			in: "foo:1000|ms|c:timer_container",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      1,
					OLabels:     map[string]string{"container_id": "timer_container"},
				},
			},
		},
		"dogstatsd container ID without tags (complex value)": {
			in: "foo:100|c|c:sha256:abcd1234efgh5678",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"container_id": "sha256:abcd1234efgh5678"},
				},
			},
		},
		"dogstatsd container ID with tags": {
			in: "foo:100|c|#tag1:bar,tag2:baz|c:container456",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz", "container_id": "container456"},
				},
			},
		},
		"dogstatsd container ID with gauge": {
			in: "foo:50|g|#tag1:value|c:gauge_container",
			out: event.Events{
				&event.GaugeEvent{
					GMetricName: "foo",
					GValue:      50,
					GLabels:     map[string]string{"tag1": "value", "container_id": "gauge_container"},
				},
			},
		},
		"dogstatsd container ID with timer": {
			in: "foo:1000|ms|#tag1:value|c:timer_container",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      1,
					OLabels:     map[string]string{"tag1": "value", "container_id": "timer_container"},
				},
			},
		},
		"dogstatsd container ID with histogram": {
			in: "foo:500|h|#tag1:value|c:hist_container",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      500,
					OLabels:     map[string]string{"tag1": "value", "container_id": "hist_container"},
				},
			},
		},
		"dogstatsd container ID malformed - no colon": {
			in:  "foo:100|c|#tag1:value|c",
			out: event.Events{},
		},
		"dogstatsd container ID malformed - no value after colon": {
			in:  "foo:100|c|#tag1:value|c:",
			out: event.Events{},
		},
		"dogstatsd container ID with complex value": {
			in: "foo:100|c|#tag1:value|c:sha256:abcd1234efgh5678",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "value", "container_id": "sha256:abcd1234efgh5678"},
				},
			},
		},
		"dogstatsd container ID with sampling": {
			in: "foo:100|c|@0.1|#service:abc,client:go|c:3a88c225dbeb98f20bbb40cbd39ef90b094ce74291ae66fbd98b7f06f2a15b86",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"service": "abc", "client": "go", "container_id": "3a88c225dbeb98f20bbb40cbd39ef90b094ce74291ae66fbd98b7f06f2a15b86"},
				},
			},
		},
		"dogstatsd container ID with sampling and histogram": {
			in: "foo:200|h|@0.5|#env:prod|c:container_hist",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      200,
					OLabels:     map[string]string{"env": "prod", "container_id": "container_hist"},
				},
				&event.ObserverEvent{
					OMetricName: "foo",
					OValue:      200,
					OLabels:     map[string]string{"env": "prod", "container_id": "container_hist"},
				},
			},
		},
		"malformed line with too many components": {
			in:  "foo:100|c|@0.1|#tag1:value|c:container|extra:component",
			out: event.Events{},
		},
		// DogStatsD v1.3 metric timestamp field (|T<unix_timestamp>).
		// The timestamp is validated for protocol correctness and then dropped.
		"dogstatsd v1.3 timestamp counter": {
			in: "page.views:15|c|#env:dev|T1656581400",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "page.views",
					CValue:      15,
					CLabels:     map[string]string{"env": "dev"},
				},
			},
		},
		"dogstatsd v1.3 timestamp gauge": {
			in: "temperature:98.6|g|#location:kitchen|T1656581400",
			out: event.Events{
				&event.GaugeEvent{
					GMetricName: "temperature",
					GValue:      98.6,
					GRelative:   false,
					GLabels:     map[string]string{"location": "kitchen"},
				},
			},
		},
		"dogstatsd v1.3 timestamp without tags": {
			in: "foo:42|c|T1656581400",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      42,
					CLabels:     map[string]string{},
				},
			},
		},
		"dogstatsd v1.3 timestamp with sampling, tags and container ID": {
			in: "requests:100|c|@0.1|#service:web|c:abc123|T1656581400",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "requests",
					CValue:      1000,
					CLabels:     map[string]string{"service": "web", "container_id": "abc123"},
				},
			},
		},
		// The timestamp is dropped without being parsed, so even a non-numeric
		// or empty timestamp value is ignored and the metric still parses.
		"dogstatsd v1.3 timestamp non-numeric is dropped": {
			in: "foo:100|c|#tag:val|Tnot-a-ts",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "val"},
				},
			},
		},
		"dogstatsd v1.3 timestamp empty value is dropped": {
			in: "foo:100|c|#tag:val|T",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "val"},
				},
			},
		},
	}

	parser := NewParser()
	parser.EnableDogstatsdParsing()
	parser.EnableInfluxdbParsing()
	parser.EnableLibratoParsing()
	parser.EnableSignalFXParsing()

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			events := parser.LineToEvents(testCase.in, *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, nopLogger)

			for j, expected := range testCase.out {
				if !reflect.DeepEqual(&expected, &events[j]) {
					t.Fatalf("Expected %#v, got %#v in scenario '%s'", expected, events[j], name)
				}
			}
		})
	}
}

func TestDisableParsingLineToEvents(t *testing.T) {
	type testCase struct {
		in  string
		out event.Events
	}

	testCases := map[string]testCase{
		"librato tag extension": {
			in: "foo#tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo#tag1=bar,tag2=baz",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"librato tag extension with tag keys unsupported by prometheus": {
			in: "foo#09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo#09digits=0,tag.with.dots=1",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"influxdb tag extension": {
			in: "foo,tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo,tag1=bar,tag2=baz",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension": {
			in: "foo.[tag1=bar,tag2=baz]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.[tag1=bar,tag2=baz]test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, tags at end of name": {
			in: "foo.test[tag1=bar,tag2=baz]:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test[tag1=bar,tag2=baz]",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, tags at beginning of name": {
			in: "[tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar,tag2=baz]foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, no tags": {
			in: "foo.[]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.[]test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, non-kv tags": {
			in: "foo.[tag1,tag2]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.[tag1,tag2]test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing closing bracket": {
			in: "[tag1=bar,tag2=bazfoo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar,tag2=bazfoo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing opening bracket": {
			in: "tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "tag1=bar,tag2=baz]foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"influxdb tag extension with tag keys unsupported by prometheus": {
			in: "foo,09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo,09digits=0,tag.with.dots=1",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension": {
			in: "foo:100|c|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with # in all keys (as sent by datadog php client)": {
			in: "foo:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with tag keys unsupported by prometheus": {
			in: "foo:100|c|#09digits:0,tag.with.dots:1",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags: ignored": {
			in: "foo:100|c|#tag_without_a_value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags (edge case)": {
			in: "foo:100|c|#tag_without_a_value,tag:value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with empty tags (edge case)": {
			in: "foo:100|c|#tag:value,,",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with sampling": {
			in: "foo:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values and sampling but without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values, sampling, and tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog histogram with extended aggregation values and tags": {
			in: "foo_histogram:0.5:120:3000:10:20000:0.01|h|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.5,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      3000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      10,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      20000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog distribution with extended aggregation values": {
			in: "foo_distribution:0.5:120:3000:10:20000:0.01|d|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.5,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      3000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      10,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      20000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog counter with invalid extended aggregation values": {
			in: "foo_counter:0.5:120:3000:10:20000:0.01|c|#tag1:bar,tag2:baz",
		},
		"datadog gauge with invalid extended aggregation values": {
			in: "foo_gauge:0.5:120:3000:10:20000:0.01|g|#tag1:bar,tag2:baz",
		},
		"datadog timing with extended aggregation values and invalid signalfx tags": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"SignalFX counter with invalid Datadog style extended aggregation values": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags counter with invalid Datadog style extended aggregation values": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and histogram type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"librato/dogstatsd mixed tag styles without sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"signalfx/dogstatsd mixed tag styles without sampling": {
			in:  "foo[tag1=foo,tag3=bing]:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"influxdb/dogstatsd mixed tag styles without sampling": {
			in:  "foo,tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"mixed tag styles with sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"datadog tag extension with multiple colons": {
			in: "foo:100|c|@0.1|#tag1:foo:bar",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag:\xc3\x28invalid",
		},
		"datadog tag extension with both valid and invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag1:valid,tag2:\xc3\x28invalid",
		},
	}

	parser := NewParser()

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			events := parser.LineToEvents(testCase.in, *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, nopLogger)

			for j, expected := range testCase.out {
				if !reflect.DeepEqual(&expected, &events[j]) {
					t.Fatalf("Expected %#v, got %#v in scenario '%s'", expected, events[j], name)
				}
			}
		})
	}
}

func TestDisableParsingDogstatsdLineToEvents(t *testing.T) {
	type testCase struct {
		in  string
		out event.Events
	}

	testCases := map[string]testCase{
		"librato tag extension": {
			in: "foo#tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"librato tag extension with tag keys unsupported by prometheus": {
			in: "foo#09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"influxdb tag extension": {
			in: "foo,tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension": {
			in: "foo.[tag1=bar,tag2=baz]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at end of name": {
			in: "foo.test[tag1=bar,tag2=baz]:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at beginning of name": {
			in: "[tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, no tags": {
			in: "foo.[]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, non-kv tags": {
			in: "foo.[tag1,tag2]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing closing bracket": {
			in: "[tag1=bar,tag2=bazfoo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar,tag2=bazfoo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing opening bracket": {
			in: "tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "tag1=bar,tag2=baz]foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"influxdb tag extension with tag keys unsupported by prometheus": {
			in: "foo,09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension": {
			in: "foo:100|c|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with # in all keys (as sent by datadog php client)": {
			in: "foo:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with tag keys unsupported by prometheus": {
			in: "foo:100|c|#09digits:0,tag.with.dots:1",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags: ignored": {
			in: "foo:100|c|#tag_without_a_value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags (edge case)": {
			in: "foo:100|c|#tag_without_a_value,tag:value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with empty tags (edge case)": {
			in: "foo:100|c|#tag:value,,",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with sampling": {
			in: "foo:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values and sampling but without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values, sampling, and tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog histogram with extended aggregation values and tags": {
			in: "foo_histogram:0.5:120:3000:10:20000:0.01|h|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.5,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      3000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      10,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      20000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog distribution with extended aggregation values": {
			in: "foo_distribution:0.5:120:3000:10:20000:0.01|d|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.5,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      3000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      10,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      20000,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog counter with invalid extended aggregation values": {
			in: "foo_counter:0.5:120:3000:10:20000:0.01|c|#tag1:bar,tag2:baz",
		},
		"datadog gauge with invalid extended aggregation values": {
			in: "foo_gauge:0.5:120:3000:10:20000:0.01|g|#tag1:bar,tag2:baz",
		},
		"datadog timing with extended aggregation values and invalid signalfx tags": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"SignalFX counter with invalid Datadog style extended aggregation values": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags counter with invalid Datadog style extended aggregation values": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and histogram type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"librato/dogstatsd mixed tag styles without sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"signalfx/dogstatsd mixed tag styles without sampling": {
			in:  "foo[tag1=foo,tag3=bing]:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"influxdb/dogstatsd mixed tag styles without sampling": {
			in:  "foo,tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"mixed tag styles with sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"datadog tag extension with multiple colons": {
			in: "foo:100|c|@0.1|#tag1:foo:bar",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag:\xc3\x28invalid",
		},
		"datadog tag extension with both valid and invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag1:valid,tag2:\xc3\x28invalid",
		},
	}

	parser := NewParser()
	parser.EnableInfluxdbParsing()
	parser.EnableLibratoParsing()
	parser.EnableSignalFXParsing()

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			events := parser.LineToEvents(testCase.in, *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, nopLogger)

			for j, expected := range testCase.out {
				if !reflect.DeepEqual(&expected, &events[j]) {
					t.Fatalf("Expected %#v, got %#v in scenario '%s'", expected, events[j], name)
				}
			}
		})
	}
}

func TestDisableParsingInfluxdbLineToEvents(t *testing.T) {
	type testCase struct {
		in  string
		out event.Events
	}

	testCases := map[string]testCase{
		"librato tag extension": {
			in: "foo#tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"librato tag extension with tag keys unsupported by prometheus": {
			in: "foo#09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"influxdb tag extension": {
			in: "foo,tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo,tag1=bar,tag2=baz",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension": {
			in: "foo.[tag1=bar,tag2=baz]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at end of name": {
			in: "foo.test[tag1=bar,tag2=baz]:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at beginning of name": {
			in: "[tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, no tags": {
			in: "foo.[]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, non-kv tags": {
			in: "foo.[tag1,tag2]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing closing bracket": {
			in: "[tag1=bar,tag2=bazfoo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar,tag2=bazfoo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing opening bracket": {
			in: "tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "tag1=bar,tag2=baz]foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"influxdb tag extension with tag keys unsupported by prometheus": {
			in: "foo,09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo,09digits=0,tag.with.dots=1",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension": {
			in: "foo:100|c|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with # in all keys (as sent by datadog php client)": {
			in: "foo:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with tag keys unsupported by prometheus": {
			in: "foo:100|c|#09digits:0,tag.with.dots:1",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension with valueless tags: ignored": {
			in: "foo:100|c|#tag_without_a_value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags (edge case)": {
			in: "foo:100|c|#tag_without_a_value,tag:value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with empty tags (edge case)": {
			in: "foo:100|c|#tag:value,,",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with sampling": {
			in: "foo:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog timings with extended aggregation values": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog timings with extended aggregation values without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values and sampling but without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values, sampling, and tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog histogram with extended aggregation values and tags": {
			in: "foo_histogram:0.5:120:3000:10:20000:0.01|h|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog distribution with extended aggregation values": {
			in: "foo_distribution:0.5:120:3000:10:20000:0.01|d|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog counter with invalid extended aggregation values": {
			in: "foo_counter:0.5:120:3000:10:20000:0.01|c|#tag1:bar,tag2:baz",
		},
		"datadog gauge with invalid extended aggregation values": {
			in: "foo_gauge:0.5:120:3000:10:20000:0.01|g|#tag1:bar,tag2:baz",
		},
		"datadog timing with extended aggregation values and invalid signalfx tags": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"SignalFX counter with invalid Datadog style extended aggregation values": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags counter with invalid Datadog style extended aggregation values": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and histogram type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"librato/dogstatsd mixed tag styles without sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"signalfx/dogstatsd mixed tag styles without sampling": {
			in:  "foo[tag1=foo,tag3=bing]:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"influxdb/dogstatsd mixed tag styles without sampling": {
			in:  "foo,tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"mixed tag styles with sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"datadog tag extension with multiple colons": {
			in: "foo:100|c|@0.1|#tag1:foo:bar",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "foo:bar"},
				},
			},
		},
		"datadog tag extension with invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag:\xc3\x28invalid",
		},
		"datadog tag extension with both valid and invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag1:valid,tag2:\xc3\x28invalid",
		},
	}

	parser := NewParser()
	parser.EnableDogstatsdParsing()
	parser.EnableLibratoParsing()
	parser.EnableSignalFXParsing()

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			events := parser.LineToEvents(testCase.in, *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, nopLogger)

			for j, expected := range testCase.out {
				if !reflect.DeepEqual(&expected, &events[j]) {
					t.Fatalf("Expected %#v, got %#v in scenario '%s'", expected, events[j], name)
				}
			}
		})
	}
}

func TestDisableParsingSignalfxLineToEvents(t *testing.T) {
	type testCase struct {
		in  string
		out event.Events
	}

	testCases := map[string]testCase{
		"librato tag extension": {
			in: "foo#tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"librato tag extension with tag keys unsupported by prometheus": {
			in: "foo#09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"influxdb tag extension": {
			in: "foo,tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension": { // parsed as influxdb tags
			in: "foo.[tag1=bar,tag2=baz]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.[tag1=bar",
					CValue:      100,
					CLabels:     map[string]string{"tag2": "baz]test"},
				},
			},
		},
		"SignalFx tag extension, tags at end of name": { // parsed as influxdb tags
			in: "foo.test[tag1=bar,tag2=baz]:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test[tag1=bar",
					CValue:      100,
					CLabels:     map[string]string{"tag2": "baz]"},
				},
			},
		},
		"SignalFx tag extension, tags at beginning of name": { // parsed as influxdb tags
			in: "[tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar",
					CValue:      100,
					CLabels:     map[string]string{"tag2": "baz]foo.test"},
				},
			},
		},
		"SignalFx tag extension, no tags": {
			in: "foo.[]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.[]test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, non-kv tags": { // parsed as influxdb tags
			in: "foo.[tag1,tag2]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.[tag1",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing closing bracket": { // parsed as influxdb tags
			in: "[tag1=bar,tag2=bazfoo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar",
					CValue:      100,
					CLabels:     map[string]string{"tag2": "bazfoo.test"},
				},
			},
		},
		"SignalFx tag extension, missing opening bracket": { // parsed as influxdb tags
			in: "tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "tag1=bar",
					CValue:      100,
					CLabels:     map[string]string{"tag2": "baz]foo.test"},
				},
			},
		},
		"influxdb tag extension with tag keys unsupported by prometheus": {
			in: "foo,09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension": {
			in: "foo:100|c|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with # in all keys (as sent by datadog php client)": {
			in: "foo:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with tag keys unsupported by prometheus": {
			in: "foo:100|c|#09digits:0,tag.with.dots:1",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension with valueless tags: ignored": {
			in: "foo:100|c|#tag_without_a_value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags (edge case)": {
			in: "foo:100|c|#tag_without_a_value,tag:value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with empty tags (edge case)": {
			in: "foo:100|c|#tag:value,,",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with sampling": {
			in: "foo:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog timings with extended aggregation values": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog timings with extended aggregation values without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values and sampling but without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values, sampling, and tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog histogram with extended aggregation values and tags": {
			in: "foo_histogram:0.5:120:3000:10:20000:0.01|h|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog distribution with extended aggregation values": {
			in: "foo_distribution:0.5:120:3000:10:20000:0.01|d|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog counter with invalid extended aggregation values": {
			in: "foo_counter:0.5:120:3000:10:20000:0.01|c|#tag1:bar,tag2:baz",
		},
		"datadog gauge with invalid extended aggregation values": {
			in: "foo_gauge:0.5:120:3000:10:20000:0.01|g|#tag1:bar,tag2:baz",
		},
		"datadog timing with extended aggregation values and invalid signalfx tags": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"SignalFX counter with invalid Datadog style extended aggregation values": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags counter with invalid Datadog style extended aggregation values": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and histogram type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"librato/dogstatsd mixed tag styles without sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"signalfx/dogstatsd mixed tag styles without sampling": {
			in:  "foo[tag1=foo,tag3=bing]:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"influxdb/dogstatsd mixed tag styles without sampling": {
			in:  "foo,tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"mixed tag styles with sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"datadog tag extension with multiple colons": {
			in: "foo:100|c|@0.1|#tag1:foo:bar",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "foo:bar"},
				},
			},
		},
		"datadog tag extension with invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag:\xc3\x28invalid",
		},
		"datadog tag extension with both valid and invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag1:valid,tag2:\xc3\x28invalid",
		},
	}

	parser := NewParser()
	parser.EnableDogstatsdParsing()
	parser.EnableInfluxdbParsing()
	parser.EnableLibratoParsing()

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			events := parser.LineToEvents(testCase.in, *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, nopLogger)

			for j, expected := range testCase.out {
				if !reflect.DeepEqual(&expected, &events[j]) {
					t.Fatalf("Expected %#v, got %#v in scenario '%s'", expected, events[j], name)
				}
			}
		})
	}
}

func TestDisableParsingLibratoLineToEvents(t *testing.T) {
	type testCase struct {
		in  string
		out event.Events
	}

	testCases := map[string]testCase{
		"librato tag extension": { // parsed as influxdb tags
			in: "foo#tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo#tag1=bar",
					CValue:      100,
					CLabels:     map[string]string{"tag2": "baz"},
				},
			},
		},
		"librato tag extension with tag keys unsupported by prometheus": { // parsed as influxdb tags
			in: "foo#09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo#09digits=0",
					CValue:      100,
					CLabels:     map[string]string{"tag_with_dots": "1"},
				},
			},
		},
		"influxdb tag extension": {
			in: "foo,tag1=bar,tag2=baz:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension": {
			in: "foo.[tag1=bar,tag2=baz]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at end of name": {
			in: "foo.test[tag1=bar,tag2=baz]:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, tags at beginning of name": {
			in: "[tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"SignalFx tag extension, no tags": {
			in: "foo.[]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, non-kv tags": {
			in: "foo.[tag1,tag2]test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing closing bracket": {
			in: "[tag1=bar,tag2=bazfoo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "[tag1=bar,tag2=bazfoo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"SignalFx tag extension, missing opening bracket": {
			in: "tag1=bar,tag2=baz]foo.test:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "tag1=bar,tag2=baz]foo.test",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"influxdb tag extension with tag keys unsupported by prometheus": {
			in: "foo,09digits=0,tag.with.dots=1:100|c",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension": {
			in: "foo:100|c|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with # in all keys (as sent by datadog php client)": {
			in: "foo:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog tag extension with tag keys unsupported by prometheus": {
			in: "foo:100|c|#09digits:0,tag.with.dots:1",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"_09digits": "0", "tag_with_dots": "1"},
				},
			},
		},
		"datadog tag extension with valueless tags: ignored": {
			in: "foo:100|c|#tag_without_a_value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{},
				},
			},
		},
		"datadog tag extension with valueless tags (edge case)": {
			in: "foo:100|c|#tag_without_a_value,tag:value",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with empty tags (edge case)": {
			in: "foo:100|c|#tag:value,,",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      100,
					CLabels:     map[string]string{"tag": "value"},
				},
			},
		},
		"datadog tag extension with sampling": {
			in: "foo:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog timings with extended aggregation values": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog timings with extended aggregation values without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values and sampling but without tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{},
				},
			},
		},
		"datadog timings with extended aggregation values, sampling, and tags": {
			in: "foo_timing:0.5:120:3000:10:20000:0.01|ms|@0.5|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.0005,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      3,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      20,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_timing",
					OValue:      0.00001,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog histogram with extended aggregation values and tags": {
			in: "foo_histogram:0.5:120:3000:10:20000:0.01|h|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_histogram",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog distribution with extended aggregation values": {
			in: "foo_distribution:0.5:120:3000:10:20000:0.01|d|#tag1:bar,tag2:baz",
			out: event.Events{
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.5,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      120,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      3000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      10,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      20000,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
				&event.ObserverEvent{
					OMetricName: "foo_distribution",
					OValue:      0.01,
					OLabels:     map[string]string{"tag1": "bar", "tag2": "baz"},
				},
			},
		},
		"datadog counter with invalid extended aggregation values": {
			in: "foo_counter:0.5:120:3000:10:20000:0.01|c|#tag1:bar,tag2:baz",
		},
		"datadog gauge with invalid extended aggregation values": {
			in: "foo_gauge:0.5:120:3000:10:20000:0.01|g|#tag1:bar,tag2:baz",
		},
		"datadog timing with extended aggregation values and invalid signalfx tags": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"SignalFX counter with invalid Datadog style extended aggregation values": {
			in: "foo.[tag1=bar,tag2=baz]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags counter with invalid Datadog style extended aggregation values": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|c",
		},
		"SignalFX no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.[]test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and timings type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"Influx no tags with invalid Datadog style extended aggregation values and histogram type": {
			in: "foo.test:0.5:120:3000:10:20000:0.01|ms",
		},
		"librato/dogstatsd mixed tag styles without sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"signalfx/dogstatsd mixed tag styles without sampling": {
			in:  "foo[tag1=foo,tag3=bing]:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"influxdb/dogstatsd mixed tag styles without sampling": {
			in:  "foo,tag1=foo,tag3=bing:100|c|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"mixed tag styles with sampling": {
			in:  "foo#tag1=foo,tag3=bing:100|c|@0.1|#tag1:bar,#tag2:baz",
			out: event.Events{},
		},
		"datadog tag extension with multiple colons": {
			in: "foo:100|c|@0.1|#tag1:foo:bar",
			out: event.Events{
				&event.CounterEvent{
					CMetricName: "foo",
					CValue:      1000,
					CLabels:     map[string]string{"tag1": "foo:bar"},
				},
			},
		},
		"datadog tag extension with invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag:\xc3\x28invalid",
		},
		"datadog tag extension with both valid and invalid utf8 tag values": {
			in: "foo:100|c|@0.1|#tag1:valid,tag2:\xc3\x28invalid",
		},
	}

	parser := NewParser()
	parser.EnableDogstatsdParsing()
	parser.EnableInfluxdbParsing()
	parser.EnableSignalFXParsing()

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			events := parser.LineToEvents(testCase.in, *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, nopLogger)

			for j, expected := range testCase.out {
				if !reflect.DeepEqual(&expected, &events[j]) {
					t.Fatalf("Expected %#v, got %#v in scenario '%s'", expected, events[j], name)
				}
			}
		})
	}
}

type recordCollector struct {
	level   slog.Level
	records []slog.Record
}

func (c *recordCollector) Enabled(_ context.Context, l slog.Level) bool { return l >= c.level }

func (c *recordCollector) Handle(_ context.Context, r slog.Record) error {
	c.records = append(c.records, r)
	return nil
}

func (c *recordCollector) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *recordCollector) WithGroup(string) slog.Handler      { return c }

func recordAttrs(r slog.Record) map[string]string {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	return attrs
}

func TestMalformedLogOnce(t *testing.T) {
	c := &recordCollector{level: slog.LevelDebug}
	p := NewParser()
	p.LineToEvents("no colon here", *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, slog.New(c))

	if len(c.records) != 1 {
		t.Fatalf("got %d records, want exactly 1", len(c.records))
	}
	r := c.records[0]
	if r.Level != LevelMalformed {
		t.Errorf("got level %v, want %v", r.Level, LevelMalformed)
	}
	attrs := recordAttrs(r)
	if attrs["reason"] != "malformed_line" || attrs["example"] != "no colon here" {
		t.Errorf("unexpected attributes: %v", attrs)
	}
}

func TestMalformedLogInfoLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	p := NewParser()
	p.EnableDogstatsdParsing()
	for _, l := range []string{"no colon here", "m:abc|c", "m:1|c|#novalue", "m:1|c|@oops"} {
		p.LineToEvents(l, *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, logger)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected no logs at info level, got:\n%s", buf.String())
	}
	if logger.Enabled(context.Background(), LevelMalformed) {
		t.Error("LevelMalformed should be disabled at info level")
	}
}

func TestMalformedLogKeepsSpecificMessage(t *testing.T) {
	c := &recordCollector{level: slog.LevelDebug}
	logger := slog.New(c)
	p := NewParser()

	events := p.LineToEvents("m:1|c|@oops", *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, logger)
	if len(events) != 1 {
		t.Fatalf("got %d events, want the counter to still be emitted", len(events))
	}
	if len(c.records) != 1 {
		t.Fatalf("got %d records, want 1", len(c.records))
	}
	if got := c.records[0].Message; got != "Invalid sampling factor" {
		t.Errorf("got message %q", got)
	}
	if got := recordAttrs(c.records[0])["reason"]; got != "invalid_sample_factor" {
		t.Errorf("got reason %q", got)
	}
}

func TestLogMalformedTruncatesOnRuneBoundary(t *testing.T) {
	// The three byte rune starts at byte 255, so it straddles the 256 byte cut.
	example := strings.Repeat("a", 255) + "€" + strings.Repeat("b", 10)
	c := &recordCollector{level: slog.LevelDebug}
	logMalformed(slog.New(c), "malformed_line", "bad line", example)

	if len(c.records) != 1 {
		t.Fatalf("got %d records, want 1", len(c.records))
	}
	got := recordAttrs(c.records[0])["example"]
	if !utf8.ValidString(got) {
		t.Errorf("example is not valid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("example %q has no ... suffix", got)
	}
	if want := strings.Repeat("a", 255) + "..."; got != want {
		t.Errorf("got %d byte example, want the rune dropped entirely", len(got))
	}

	// Input that fits is passed through untouched.
	c.records = nil
	logMalformed(slog.New(c), "malformed_line", "bad line", strings.Repeat("a", maxExampleLen))
	if got := recordAttrs(c.records[0])["example"]; len(got) != maxExampleLen {
		t.Errorf("got %d bytes, want %d", len(got), maxExampleLen)
	}
}

func TestLogMalformedNoAllocsWhenDisabled(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo}))
	example := strings.Repeat("x", 1000)
	allocs := testing.AllocsPerRun(100, func() {
		logMalformed(logger, "malformed_line", "bad line", example)
	})
	if allocs != 0 {
		t.Errorf("got %v allocs, want 0", allocs)
	}
}

func TestMalformedLogIllegalEvent(t *testing.T) {
	c := &recordCollector{level: slog.LevelDebug}
	p := NewParser()

	// Sets parse fine but buildEvent rejects them.
	events := p.LineToEvents("m:1|s", *nopSampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, slog.New(c))
	if len(events) != 0 {
		t.Fatalf("got %d events, want 0", len(events))
	}
	if len(c.records) != 1 {
		t.Fatalf("got %d records, want 1", len(c.records))
	}
	if got := c.records[0].Message; got != "Error building event" {
		t.Errorf("got message %q", got)
	}
	attrs := recordAttrs(c.records[0])
	if attrs["reason"] != "illegal_event" || attrs["example"] != "m:1|s" || attrs["error"] == "" {
		t.Errorf("unexpected attrs %v", attrs)
	}
}

func TestLogMalformedErrorNoAllocsWhenDisabled(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo}))
	err := fmt.Errorf("bad stat type %s", "x")
	allocs := testing.AllocsPerRun(100, func() {
		logMalformedError(logger, "illegal_event", "Error building event", "m:1|x", err)
	})
	if allocs != 0 {
		t.Errorf("got %v allocs, want 0", allocs)
	}
}

func TestLineToEventsNonFiniteValue(t *testing.T) {
	parser := NewParser()

	for _, in := range []string{
		"foo:NaN|c",
		"foo:nan|g",
		"foo:NaN|ms",
		"foo:NaN|h",
		"foo:Inf|c",
		"foo:+Inf|g",
		"foo:-Infinity|d",
	} {
		t.Run(in, func(t *testing.T) {
			sampleErrors := prometheus.NewCounterVec(
				prometheus.CounterOpts{Name: "statsd_exporter_sample_errors_total"},
				[]string{"reason"},
			)

			events := parser.LineToEvents(in, *sampleErrors, nopSamplesReceived, nopTagErrors, nopTagsReceived, nopLogger)
			if len(events) != 0 {
				t.Errorf("got %d events, want 0", len(events))
			}
			var m dto.Metric
			if err := sampleErrors.WithLabelValues("malformed_value").Write(&m); err != nil {
				t.Fatal(err)
			}
			if got := m.GetCounter().GetValue(); got != 1 {
				t.Errorf("got %v malformed_value errors, want 1", got)
			}
		})
	}
}
