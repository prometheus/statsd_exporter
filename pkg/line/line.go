// Copyright 2013 The Prometheus Authors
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
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus/statsd_exporter/pkg/event"
	"github.com/prometheus/statsd_exporter/pkg/mapper"
)

// LevelMalformed is used for malformed StatsD input logs so callers can
// throttle and promote them to Warn without enabling full Debug logging.
const LevelMalformed = slog.LevelDebug + 1

// maxExampleLen caps how much of an offending line ends up in a log record.
const maxExampleLen = 256

// logMalformed logs malformed input once, at LevelMalformed. It does no work
// when the logger has that level disabled.
func logMalformed(logger *slog.Logger, reason, msg, example string) {
	ctx := context.Background()
	if !logger.Enabled(ctx, LevelMalformed) {
		return
	}
	logger.LogAttrs(ctx, LevelMalformed, msg,
		slog.String("reason", reason),
		slog.String("example", truncateExample(example)),
	)
}

// logMalformedError is logMalformed for input rejected with an error. The
// error text is only read once the level is known to be enabled.
func logMalformedError(logger *slog.Logger, reason, msg, example string, err error) {
	ctx := context.Background()
	if !logger.Enabled(ctx, LevelMalformed) {
		return
	}
	logger.LogAttrs(ctx, LevelMalformed, msg,
		slog.String("reason", reason),
		slog.String("example", truncateExample(example)),
		slog.String("error", err.Error()),
	)
}

// truncateExample cuts example to at most maxExampleLen bytes on a rune
// boundary and marks the cut with "...".
func truncateExample(example string) string {
	if len(example) <= maxExampleLen {
		return example
	}
	n := maxExampleLen
	for n > 0 && !utf8.RuneStart(example[n]) {
		n--
	}
	return example[:n] + "..."
}

// Parser is a struct to hold configuration for parsing behavior
type Parser struct {
	DogstatsdTagsEnabled bool
	InfluxdbTagsEnabled  bool
	LibratoTagsEnabled   bool
	SignalFXTagsEnabled  bool
}

// NewParser returns a new line parser
func NewParser() *Parser {
	p := Parser{}
	return &p
}

// EnableDogstatsdParsing option to enable dogstatsd tag parsing
func (p *Parser) EnableDogstatsdParsing() {
	p.DogstatsdTagsEnabled = true
}

// EnableInfluxdbParsing option to enable influxdb tag parsing
func (p *Parser) EnableInfluxdbParsing() {
	p.InfluxdbTagsEnabled = true
}

// EnableLibratoParsing option to enable librato tag parsing
func (p *Parser) EnableLibratoParsing() {
	p.LibratoTagsEnabled = true
}

// EnableSignalFXParsing option to enable signalfx tag parsing
func (p *Parser) EnableSignalFXParsing() {
	p.SignalFXTagsEnabled = true
}

func buildEvent(statType, metric string, value float64, relative bool, labels map[string]string) (event.Event, error) {
	switch statType {
	case "c":
		return &event.CounterEvent{
			CMetricName: metric,
			CValue:      float64(value),
			CLabels:     labels,
		}, nil
	case "g":
		return &event.GaugeEvent{
			GMetricName: metric,
			GValue:      float64(value),
			GRelative:   relative,
			GLabels:     labels,
		}, nil
	case "ms":
		return &event.ObserverEvent{
			OMetricName: metric,
			OValue:      float64(value) / 1000, // prometheus presumes seconds, statsd millisecond
			OLabels:     labels,
		}, nil
	case "h", "d":
		return &event.ObserverEvent{
			OMetricName: metric,
			OValue:      float64(value),
			OLabels:     labels,
		}, nil
	case "s":
		return nil, fmt.Errorf("no support for StatsD sets")
	default:
		return nil, fmt.Errorf("bad stat type %s", statType)
	}
}

func parseTag(component, tag string, separator rune, labels map[string]string, tagErrors prometheus.Counter, logger *slog.Logger) {
	// Entirely empty tag is an error
	if len(tag) == 0 {
		tagErrors.Inc()
		logMalformed(logger, "malformed_tag", "Empty name tag", component)
		return
	}

	for i, c := range tag {
		if c == separator {
			k := tag[:i]
			v := tag[i+1:]

			if len(k) == 0 || len(v) == 0 {
				// Empty key or value is an error
				tagErrors.Inc()
				logMalformed(logger, "malformed_tag", "Malformed name tag", component)
			} else {
				labels[mapper.EscapeMetricName(k)] = v
			}
			return
		}
	}

	// Missing separator (no value) is an error
	tagErrors.Inc()
	logMalformed(logger, "malformed_tag", "Malformed name tag", component)
}

func parseNameTags(component string, labels map[string]string, tagErrors prometheus.Counter, logger *slog.Logger) {
	lastTagEndIndex := 0
	for i, c := range component {
		if c == ',' {
			tag := component[lastTagEndIndex:i]
			lastTagEndIndex = i + 1
			parseTag(component, tag, '=', labels, tagErrors, logger)
		}
	}

	// If we're not off the end of the string, add the last tag
	if lastTagEndIndex < len(component) {
		tag := component[lastTagEndIndex:]
		parseTag(component, tag, '=', labels, tagErrors, logger)
	}
}

func trimLeftHash(s string) string {
	if s != "" && s[0] == '#' {
		return s[1:]
	}
	return s
}

func (p *Parser) ParseDogStatsDTags(component string, labels map[string]string, tagErrors prometheus.Counter, logger *slog.Logger) {
	if p.DogstatsdTagsEnabled {
		lastTagEndIndex := 0
		for i, c := range component {
			if c == ',' {
				tag := component[lastTagEndIndex:i]
				lastTagEndIndex = i + 1
				parseTag(component, trimLeftHash(tag), ':', labels, tagErrors, logger)
			}
		}

		// If we're not off the end of the string, add the last tag
		if lastTagEndIndex < len(component) {
			tag := component[lastTagEndIndex:]
			parseTag(component, trimLeftHash(tag), ':', labels, tagErrors, logger)
		}
	}
}

func (p *Parser) parseNameAndTags(name string, labels map[string]string, tagErrors prometheus.Counter, logger *slog.Logger) string {
	if p.SignalFXTagsEnabled {
		// check for SignalFx tags first
		// `[` delimits start of tags by SignalFx
		// `]` delimits end of tags by SignalFx
		// https://docs.signalfx.com/en/latest/integrations/agent/monitors/collectd-statsd.html
		startIdx := strings.IndexRune(name, '[')
		endIdx := strings.IndexRune(name, ']')

		switch {
		case startIdx != -1 && endIdx != -1:
			// good signalfx tags
			parseNameTags(name[startIdx+1:endIdx], labels, tagErrors, logger)
			return name[:startIdx] + name[endIdx+1:]
		case (startIdx != -1) != (endIdx != -1):
			// only one bracket, return unparsed
			logMalformed(logger, "invalid_signalfx_tags", "invalid SignalFx tags, not parsing", name)
			tagErrors.Inc()
			return name
		}
	}

	for i, c := range name {
		// `#` delimits start of tags by Librato
		// https://www.librato.com/docs/kb/collect/collection_agents/stastd/#stat-level-tags
		// `,` delimits start of tags by InfluxDB
		// https://www.influxdata.com/blog/getting-started-with-sending-statsd-metrics-to-telegraf-influxdb/#introducing-influx-statsd
		if (c == '#' && p.LibratoTagsEnabled) || (c == ',' && p.InfluxdbTagsEnabled) {
			parseNameTags(name[i+1:], labels, tagErrors, logger)
			return name[:i]
		}
	}
	return name
}

func (p *Parser) LineToEvents(line string, sampleErrors prometheus.CounterVec, samplesReceived, tagErrors, tagsReceived prometheus.Counter, logger *slog.Logger) event.Events {
	events := event.Events{}
	if line == "" {
		return events
	}

	elements := strings.SplitN(line, ":", 2)
	if len(elements) < 2 || len(elements[0]) == 0 || !utf8.ValidString(line) {
		sampleErrors.WithLabelValues("malformed_line").Inc()
		logMalformed(logger, "malformed_line", "bad line", line)
		return events
	}

	labels := map[string]string{}
	metric := p.parseNameAndTags(elements[0], labels, tagErrors, logger)
	usingDogStatsDTags := strings.Contains(elements[1], "|#")
	if usingDogStatsDTags && len(labels) > 0 {
		// using DogStatsD tags

		// don't allow mixed tagging styles
		sampleErrors.WithLabelValues("mixed_tagging_styles").Inc()
		logMalformed(logger, "mixed_tagging_styles", "bad line: multiple tagging styles", line)
		return events
	}

	// A DogStatsD line may carry a v1.2 container ID field (|c:<id>) without any
	// |# tags. The container ID field is always the final pipe-delimited field and
	// its value may itself contain ':' (for example |c:sha256:...), so such a line
	// must skip the legacy multi-metric ':' split below, which would otherwise
	// shred the field and drop the sample as malformed_container_id. A valid legacy
	// line always ends in a bare stat type (c, g, ms, ...), never "c:<id>", so this
	// check does not affect legacy multi-metric parsing.
	usingDogStatsDContainerID := false
	if idx := strings.LastIndex(elements[1], "|"); idx >= 0 {
		if last := elements[1][idx+1:]; strings.HasPrefix(last, "c:") && len(last) > len("c:") {
			usingDogStatsDContainerID = true
		}
	}

	var samples []string
	lineParts := strings.SplitN(elements[1], "|", 3)
	if len(lineParts) < 2 {
		sampleErrors.WithLabelValues("not_enough_parts_after_colon").Inc()
		logMalformed(logger, "not_enough_parts_after_colon", "bad line: not enough '|'-delimited parts after first ':'", line)
		return events
	}
	if strings.Contains(lineParts[0], ":") {
		// handle DogStatsD extended aggregation
		isValidAggType := false
		switch lineParts[1] {
		case
			"ms", // timer
			"h",  // histogram
			"d":  // distribution
			isValidAggType = true
		}

		if isValidAggType {
			aggValues := strings.Split(lineParts[0], ":")
			aggLines := make([]string, len(aggValues))
			_, aggLineSuffix, _ := strings.Cut(elements[1], "|")

			for i, aggValue := range aggValues {
				aggLines[i] = strings.Join([]string{aggValue, aggLineSuffix}, "|")
			}
			samples = aggLines
		} else {
			sampleErrors.WithLabelValues("invalid_extended_aggregate_type").Inc()
			logMalformed(logger, "invalid_extended_aggregate_type", "bad line: invalid extended aggregate type", line)
			return events
		}
	} else if usingDogStatsDTags || usingDogStatsDContainerID {
		// disable multi-metrics for DogStatsD lines (|# tags and/or |c: container ID)
		samples = elements[1:]
	} else {
		samples = strings.Split(elements[1], ":")
	}

samples:
	for _, sample := range samples {
		samplesReceived.Inc()
		components := strings.Split(sample, "|")
		if len(components) < 2 || len(components) > 6 {
			sampleErrors.WithLabelValues("malformed_component").Inc()
			logMalformed(logger, "malformed_component", "bad component", line)
			continue
		}
		valueStr, statType := components[0], components[1]

		relative := false
		if strings.Index(valueStr, "+") == 0 || strings.Index(valueStr, "-") == 0 {
			relative = true
		}

		value, err := strconv.ParseFloat(valueStr, 64)
		// ParseFloat accepts NaN and Inf. One such sample would stick in a
		// counter or in the sum of a histogram until the series is removed.
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			logMalformed(logger, "malformed_value", "bad value", line)
			sampleErrors.WithLabelValues("malformed_value").Inc()
			continue
		}

		multiplyEvents := 1
		if len(components) >= 3 {
			for _, component := range components[2:] {
				if len(component) == 0 {
					logMalformed(logger, "malformed_component", "Empty component", line)
					sampleErrors.WithLabelValues("malformed_component").Inc()
					continue samples
				}
			}

			for _, component := range components[2:] {
				switch component[0] {
				case '@':

					samplingFactor, err := strconv.ParseFloat(component[1:], 64)
					if err != nil {
						logMalformed(logger, "invalid_sample_factor", "Invalid sampling factor", line)
						sampleErrors.WithLabelValues("invalid_sample_factor").Inc()
					}
					if samplingFactor == 0 {
						samplingFactor = 1
					}

					if statType == "g" {
						continue
					} else if statType == "c" {
						value /= samplingFactor
					} else if statType == "ms" || statType == "h" || statType == "d" {
						multiplyEvents = int(1 / samplingFactor)
					}
				case '#':
					p.ParseDogStatsDTags(component[1:], labels, tagErrors, logger)
				case 'c':
					// Handle DogStatsD v1.2 container ID suffix (e.g., |c:<container_id>)
					if strings.HasPrefix(component, "c:") && len(component) > 2 {
						labels["container_id"] = component[2:]
					} else {
						logMalformed(logger, "malformed_container_id", "Malformed container ID section", line)
						sampleErrors.WithLabelValues("malformed_container_id").Inc()
						continue samples
					}
				case 'T':
					// Drop the DogStatsD v1.3 metric timestamp (e.g., |T1656581400).
					// statsd_exporter exposes metrics over a pull-based Prometheus
					// endpoint and does not forward per-sample source timestamps, so
					// the timestamp carries no usable information. We deliberately do
					// not parse or validate it to avoid wasting CPU on the hot path.
				default:
					logMalformed(logger, "invalid_sample_factor", "Invalid sampling factor, tag section, or container ID section", line)
					sampleErrors.WithLabelValues("invalid_sample_factor").Inc()
					continue samples
				}
			}
		}

		if len(labels) > 0 {
			tagsReceived.Inc()
		}

		for i := 0; i < multiplyEvents; i++ {
			event, err := buildEvent(statType, metric, value, relative, labels)
			if err != nil {
				logMalformedError(logger, "illegal_event", "Error building event", line, err)
				sampleErrors.WithLabelValues("illegal_event").Inc()
				continue
			}
			events = append(events, event)
		}
	}
	return events
}
