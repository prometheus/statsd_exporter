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

package listener

import (
	"bufio"
	"io"
	"iter"
	"log/slog"
	"net"
	"os"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/prometheus/statsd_exporter/pkg/event"
	"github.com/prometheus/statsd_exporter/pkg/relay"
)

type Parser interface {
	LineToEvents(line string, sampleErrors prometheus.CounterVec, samplesReceived, tagErrors, tagsReceived prometheus.Counter, logger *slog.Logger) event.Events
}

// splitPacketLines yields lines from a datagram, ignoring a single trailing newline
// so that line counting matches the TCP listener's bufio.ReadLine behaviour.
func splitPacketLines(packet []byte) iter.Seq[string] {
	return strings.SplitSeq(strings.TrimSuffix(string(packet), "\n"), "\n")
}

type StatsDUDPListener struct {
	Conn            *net.UDPConn
	EventHandler    event.EventHandler
	Logger          *slog.Logger
	LineParser      Parser
	UDPPackets      prometheus.Counter
	UDPPacketDrops  prometheus.Counter
	LinesReceived   prometheus.Counter
	EventsFlushed   prometheus.Counter
	Relay           *relay.Relay
	SampleErrors    prometheus.CounterVec
	SamplesReceived prometheus.Counter
	TagErrors       prometheus.Counter
	TagsReceived    prometheus.Counter
	UdpPacketQueue  chan []byte
}

func (l *StatsDUDPListener) SetEventHandler(eh event.EventHandler) {
	l.EventHandler = eh
}

func (l *StatsDUDPListener) Listen() {
	buf := make([]byte, 65535)
	go l.ProcessUdpPacketQueue()
	for {
		n, _, err := l.Conn.ReadFromUDP(buf)
		if err != nil {
			// https://github.com/golang/go/issues/4373
			// ignore net: errClosing error as it will occur during shutdown
			if strings.HasSuffix(err.Error(), "use of closed network connection") {
				return
			}
			l.Logger.Error("error reading from UDP connection", "err", err)
			return
		}

		l.EnqueueUdpPacket(buf, n)
	}
}

func (l *StatsDUDPListener) EnqueueUdpPacket(packet []byte, n int) {
	l.UDPPackets.Inc()
	packetCopy := make([]byte, n)
	copy(packetCopy, packet)
	select {
	case l.UdpPacketQueue <- packetCopy:
		// do nothing
	default:
		l.UDPPacketDrops.Inc()
	}
}

func (l *StatsDUDPListener) ProcessUdpPacketQueue() {
	for {
		packet := <-l.UdpPacketQueue
		l.HandlePacket(packet)
	}
}

func (l *StatsDUDPListener) HandlePacket(packet []byte) {
	for line := range splitPacketLines(packet) {
		l.Logger.Debug("Incoming line", "proto", "udp", "line", line)
		l.LinesReceived.Inc()
		if l.Relay != nil && len(line) > 0 {
			l.Relay.RelayLine(line)
		}
		l.EventHandler.Queue(l.LineParser.LineToEvents(line, l.SampleErrors, l.SamplesReceived, l.TagErrors, l.TagsReceived, l.Logger))
	}
}

type StatsDTCPListener struct {
	Conn            *net.TCPListener
	EventHandler    event.EventHandler
	Logger          *slog.Logger
	LineParser      Parser
	LinesReceived   prometheus.Counter
	EventsFlushed   prometheus.Counter
	Relay           *relay.Relay
	SampleErrors    prometheus.CounterVec
	SamplesReceived prometheus.Counter
	TagErrors       prometheus.Counter
	TagsReceived    prometheus.Counter
	TCPConnections  prometheus.Counter
	TCPErrors       prometheus.Counter
	TCPLineTooLong  prometheus.Counter
}

func (l *StatsDTCPListener) SetEventHandler(eh event.EventHandler) {
	l.EventHandler = eh
}

func (l *StatsDTCPListener) Listen() {
	for {
		c, err := l.Conn.AcceptTCP()
		if err != nil {
			// https://github.com/golang/go/issues/4373
			// ignore net: errClosing error as it will occur during shutdown
			if strings.HasSuffix(err.Error(), "use of closed network connection") {
				return
			}
			l.Logger.Error("AcceptTCP failed", "error", err)
			os.Exit(1)
		}
		go l.HandleConn(c)
	}
}

func (l *StatsDTCPListener) HandleConn(c *net.TCPConn) {
	defer c.Close()

	l.TCPConnections.Inc()

	r := bufio.NewReader(c)
	for {
		line, isPrefix, err := r.ReadLine()
		if err != nil {
			if err != io.EOF {
				l.TCPErrors.Inc()
				l.Logger.Debug("Read failed", "addr", c.RemoteAddr(), "error", err)
			}
			break
		}
		l.Logger.Debug("Incoming line", "proto", "tcp", "line", string(line))
		if isPrefix {
			l.TCPLineTooLong.Inc()
			l.Logger.Debug("Read failed: line too long", "addr", c.RemoteAddr())
			break
		}
		l.LinesReceived.Inc()
		if l.Relay != nil && len(line) > 0 {
			l.Relay.RelayLine(string(line))
		}
		l.EventHandler.Queue(l.LineParser.LineToEvents(string(line), l.SampleErrors, l.SamplesReceived, l.TagErrors, l.TagsReceived, l.Logger))
	}
}

type StatsDUnixgramListener struct {
	Conn            *net.UnixConn
	EventHandler    event.EventHandler
	Logger          *slog.Logger
	LineParser      Parser
	UnixgramPackets prometheus.Counter
	LinesReceived   prometheus.Counter
	EventsFlushed   prometheus.Counter
	Relay           *relay.Relay
	SampleErrors    prometheus.CounterVec
	SamplesReceived prometheus.Counter
	TagErrors       prometheus.Counter
	TagsReceived    prometheus.Counter
}

func (l *StatsDUnixgramListener) SetEventHandler(eh event.EventHandler) {
	l.EventHandler = eh
}

func (l *StatsDUnixgramListener) Listen() {
	buf := make([]byte, 65535)
	for {
		n, _, err := l.Conn.ReadFromUnix(buf)
		if err != nil {
			// https://github.com/golang/go/issues/4373
			// ignore net: errClosing error as it will occur during shutdown
			if strings.HasSuffix(err.Error(), "use of closed network connection") {
				return
			}
			l.Logger.Error("error reading from unixgram connection", "err", err)
			os.Exit(1)
		}
		l.HandlePacket(buf[:n])
	}
}

func (l *StatsDUnixgramListener) HandlePacket(packet []byte) {
	l.UnixgramPackets.Inc()
	for line := range splitPacketLines(packet) {
		l.Logger.Debug("Incoming line", "proto", "unixgram", "line", line)
		l.LinesReceived.Inc()
		if l.Relay != nil && len(line) > 0 {
			l.Relay.RelayLine(line)
		}
		l.EventHandler.Queue(l.LineParser.LineToEvents(line, l.SampleErrors, l.SamplesReceived, l.TagErrors, l.TagsReceived, l.Logger))
	}
}
