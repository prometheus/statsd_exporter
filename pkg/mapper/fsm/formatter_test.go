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

package fsm

import "testing"

func TestTemplateFormatterLiteralPercent(t *testing.T) {
	tests := []struct {
		name         string
		template     string
		captureCount int
		metric       string
		captures     []string
		want         string
	}{
		{"percent after capture", "${1}%", 1, "a.b", []string{"b"}, "b%"},
		{"percent before capture", "100%_$1", 1, "a.b", []string{"b"}, "100%_b"},
		{"percent verb lookalike", "${1}_%d", 1, "a.b", []string{"b"}, "b_%d"},
		{"percent without capture", "50%", 1, "a.b", []string{"b"}, "50%"},
		{"percent with only out of range capture", "50%_$2", 1, "a.b", []string{"b"}, "50%_"},
		{"percent with metric name", "$0%", 1, "a.b", []string{"b"}, "a.b%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewTemplateFormatter(tt.template, tt.captureCount).Format(tt.metric, tt.captures)
			if got != tt.want {
				t.Errorf("Format(%q) = %q, want %q", tt.template, got, tt.want)
			}
		})
	}
}
