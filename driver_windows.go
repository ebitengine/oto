// Copyright 2022 The Oto Authors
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

package oto

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/oto/v3/internal/mux"
)

var errDeviceNotFound = errors.New("oto: device not found")

type windowsBackend interface {
	// run consumes the mux on its own goroutine. Suspend and Resume
	// can be called before run, and must not wait for it to start.
	run()
	Suspend() error
	Resume() error
	Err() error
}

type context struct {
	mux *mux.Mux

	// m guards the requested state and the handoff to the selected backend.
	backend   windowsBackend
	suspended bool
	m         sync.Mutex

	ready chan struct{}
	err   atomicError
}

func newContext(sampleRate int, channelCount int, format mux.Format, bufferSizeInBytes int, _ string) (*context, chan struct{}, error) {
	ctx := &context{
		mux:   mux.New(sampleRate, channelCount, format),
		ready: make(chan struct{}),
	}
	// TODO: Report when the frames are played with ctx.mux.SetPlayed, from the
	// delay: on WASAPI, the frames written less the position IAudioClock reports;
	// on WinMM, the frames written less the position waveOutGetPosition reports.

	// Initializing drivers might take some time. Do this asynchronously.
	go func() {
		defer close(ctx.ready)

		xc, err0 := newWASAPIContext(sampleRate, channelCount, ctx.mux, bufferSizeInBytes)
		if err0 == nil {
			ctx.startBackend(xc)
			return
		}

		wc, err1 := newWinMMContext(sampleRate, channelCount, ctx.mux, bufferSizeInBytes)
		if err1 == nil {
			ctx.startBackend(wc)
			return
		}

		if errors.Is(err0, errDeviceNotFound) && errors.Is(err1, errDeviceNotFound) {
			ctx.startBackend(&nullContext{
				sampleRate:   sampleRate,
				channelCount: channelCount,
				mux:          ctx.mux,
			})
			return
		}

		ctx.err.Join(fmt.Errorf("oto: initialization failed: WASAPI: %w, WinMM: %w", err0, err1))
	}()

	return ctx, ctx.ready, nil
}

// startBackend applies any suspension requested during device initialization
// before the first read from the mux. Device initialization never holds m.
func (c *context) startBackend(backend windowsBackend) {
	c.m.Lock()
	defer c.m.Unlock()

	if c.suspended {
		c.err.Join(backend.Suspend())
	}
	c.backend = backend
	go backend.run()
}

func (c *context) Suspend() error {
	c.m.Lock()
	defer c.m.Unlock()

	c.suspended = true
	if c.backend != nil {
		return c.backend.Suspend()
	}
	return nil
}

func (c *context) Resume() error {
	c.m.Lock()
	defer c.m.Unlock()

	c.suspended = false
	if c.backend != nil {
		return c.backend.Resume()
	}
	return nil
}

func (c *context) Err() error {
	if err := c.err.Load(); err != nil {
		return err
	}

	select {
	case <-c.ready:
	default:
		return nil
	}

	// The backend is set once, before ready is closed.
	if c.backend != nil {
		return c.backend.Err()
	}
	return nil
}

type nullContext struct {
	sampleRate   int
	channelCount int
	mux          *mux.Mux

	suspended atomic.Bool
}

func (c *nullContext) run() {
	var buf32 [4096]float32
	sleep := time.Duration(float64(time.Second) * float64(len(buf32)) / float64(c.channelCount) / float64(c.sampleRate))
	for {
		if c.suspended.Load() {
			time.Sleep(time.Second)
			continue
		}

		c.mux.ReadFloat32s(buf32[:])
		time.Sleep(sleep)
	}
}

func (c *nullContext) Suspend() error {
	c.suspended.Store(true)
	return nil
}

func (c *nullContext) Resume() error {
	c.suspended.Store(false)
	return nil
}

func (*nullContext) Err() error {
	return nil
}
