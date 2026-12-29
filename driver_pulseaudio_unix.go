// Copyright 2026 The Oto Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !android && !darwin && !js && !windows && !nintendosdk && !playstation5

package oto

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"

	"github.com/ebitengine/oto/v3/internal/mux"
)

type pulseContext struct {
	client *pulse.Client
	stream *pulse.PlaybackStream

	suspended bool
	// started is set once the server has started the stream. It is guarded by cond.L.
	started bool
	cond    *sync.Cond

	// reportGen is guarded by cond.L. It changes on every Suspend, so that a
	// playback report measured before a Suspend is dropped.
	reportGen int

	// frameSize is the byte size of a frame of the stream.
	frameSize int

	mux *mux.Mux
	err atomicError
}

// pulseReportInterval is how often the PulseAudio backend asks the server which
// frame of the stream it plays.
const pulseReportInterval = 100 * time.Millisecond

func newPulseContext(sampleRate int, channelCount int, mux *mux.Mux, bufferSizeInBytes int, applicationName string) (*pulseContext, error) {
	c := &pulseContext{
		cond:      sync.NewCond(&sync.Mutex{}),
		frameSize: channelCount * 4,
		mux:       mux,
	}

	if applicationName == "" {
		if name, _ := os.Executable(); name != "" {
			applicationName = filepath.Base(name)
		} else {
			applicationName = "Oto"
		}
	}

	client, err := pulse.NewClient(pulse.ClientApplicationName(applicationName))
	if err != nil {
		return nil, fmt.Errorf("oto: PulseAudio client initialization failed: %w", err)
	}
	c.client = client

	options := []pulse.PlaybackOption{
		pulse.PlaybackMediaName(applicationName),
	}
	switch channelCount {
	case 1:
		options = append(options, pulse.PlaybackMono)
	case 2:
		options = append(options, pulse.PlaybackStereo)
	default:
		c.client.Close()
		return nil, fmt.Errorf("oto: PulseAudio backend supports only mono or stereo output: %d", channelCount)
	}
	options = append(options, pulse.PlaybackSampleRate(sampleRate))
	{
		latency := float64(bufferSizeInBytes) / float64(sampleRate*channelCount*4)
		if latency <= 0 {
			// If no buffer size is specified, default to a 100ms latency.
			// Without this, PulseAudio uses its own large default buffer (~2s),
			// which causes a noticeable delay before audio starts playing.
			latency = 0.1
		}
		options = append(options, pulse.PlaybackLatency(latency))
	}

	stream, err := c.client.NewPlayback(pulse.Float32Reader(c.read), options...)
	if err != nil {
		c.client.Close()
		return nil, fmt.Errorf("oto: PulseAudio playback initialization failed: %w", err)
	}
	c.stream = stream

	return c, nil
}

// Start starts the stream, and waits until the server has started it.
func (c *pulseContext) Start() {
	c.stream.Start()
	c.setStarted()

	go c.reportPlayed()
}

func (c *pulseContext) setStarted() {
	c.cond.L.Lock()
	defer c.cond.L.Unlock()

	c.started = true
}

// reportPlayed reports to the mux which frame of the stream is played, every
// pulseReportInterval, until the stream fails.
func (c *pulseContext) reportPlayed() {
	t := time.NewTicker(pulseReportInterval)
	defer t.Stop()

	for range t.C {
		if c.Err() != nil {
			c.mux.ClearPlayed()
			return
		}

		gen, ok := c.reportState()
		if !ok {
			continue
		}

		sent := time.Now()
		var reply proto.GetPlaybackLatencyReply
		err := c.client.RawRequest(&proto.GetPlaybackLatency{
			StreamIndex: c.stream.StreamIndex(),
			Time:        protoTime(sent),
		}, &reply)
		if err != nil || !reply.Running {
			c.mux.ClearPlayed()
			continue
		}
		// When the server replies, the sink takes the frame at ReadIndex next, and
		// plays it after the sink's latency.
		replied := sent.Add(time.Since(sent) / 2)
		c.setPlayed(gen, reply.ReadIndex/int64(c.frameSize), replied.Add(time.Duration(reply.Latency)*time.Microsecond))
	}
}

// reportState returns the current report generation, and whether a report
// should be made, which is while the context plays.
func (c *pulseContext) reportState() (int, bool) {
	c.cond.L.Lock()
	defer c.cond.L.Unlock()

	return c.reportGen, !c.suspended
}

// setPlayed reports a frame and its playing time to the mux, if no Suspend has
// come since the report generation gen.
func (c *pulseContext) setPlayed(gen int, frame int64, at time.Time) {
	c.cond.L.Lock()
	defer c.cond.L.Unlock()

	if gen == c.reportGen {
		c.mux.SetPlayed(frame, at)
	}
}

func protoTime(t time.Time) proto.Time {
	return proto.Time{
		Seconds:      uint32(t.Unix()),
		Microseconds: uint32(t.Nanosecond() / 1000),
	}
}

// read fills buf with the players' audio. While the context is suspended, read
// blocks, or fills buf with silence if the stream has not started yet, as the
// server starts the stream only after it gets enough data.
func (c *pulseContext) read(buf []float32) (int, error) {
	// Keep the lock while reading the mux, so that no audio is consumed after
	// Suspend returns.
	c.cond.L.Lock()
	defer c.cond.L.Unlock()

	for c.started && c.suspended && c.err.Load() == nil {
		c.cond.Wait()
	}
	if err := c.err.Load(); err != nil {
		return 0, err
	}

	if c.suspended {
		c.mux.ReadSilence(buf)
	} else {
		c.mux.ReadFloat32s(buf)
	}
	return len(buf), nil
}

// setSuspended updates the suspended state. Suspending clears the playback
// report, and resuming wakes up a waiting reader.
func (c *pulseContext) setSuspended(suspended bool) error {
	c.cond.L.Lock()
	defer c.cond.L.Unlock()

	if err := c.err.Load(); err != nil {
		return err
	}
	// The stream resets its error without a lock while starting.
	if c.started {
		if err := c.stream.Error(); err != nil {
			return fmt.Errorf("oto: PulseAudio error: %w", err)
		}
	}

	c.suspended = suspended
	if suspended {
		c.reportGen++
		c.mux.ClearPlayed()
	} else {
		c.cond.Signal()
	}
	return nil
}

// Suspend stops the playback. Audio that the server has already buffered still plays.
func (c *pulseContext) Suspend() error {
	return c.setSuspended(true)
}

func (c *pulseContext) Resume() error {
	return c.setSuspended(false)
}

func (c *pulseContext) Err() error {
	if err := c.err.Load(); err != nil {
		return err
	}
	if err := c.stream.Error(); err != nil {
		return fmt.Errorf("oto: PulseAudio error: %w", err)
	}
	return nil
}
