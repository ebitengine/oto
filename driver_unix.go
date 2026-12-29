// Copyright 2021 The Oto Authors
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
	"sync"

	"github.com/ebitengine/oto/v3/internal/mux"
)

// unixBackend is the part of a context that talks to the actual audio device.
type unixBackend interface {
	// Start starts consuming the mux. It is called once, and might block until the device starts.
	// Suspend and Resume can be called before and during Start, and must not wait for it.
	// While suspended, Start must not consume the players' audio.
	Start()

	Suspend() error
	Resume() error
	Err() error
}

// newALSAContext creates the ALSA fallback backend without starting it. driver_alsa_unix.go's init
// sets it on the platforms where that file is built; it is nil elsewhere (e.g. OpenBSD), in which
// case only the PulseAudio backend is attempted.
var newALSAContext func(sampleRate, channelCount int, mux *mux.Mux, bufferSizeInBytes int) (unixBackend, error)

type context struct {
	mux *mux.Mux

	// backend is set once by startBackend, before ready is closed. m guards it until then.
	backend unixBackend

	// suspended is the state last requested by Suspend or Resume. It is guarded by m.
	suspended bool
	m         sync.Mutex

	ready chan struct{}
	err   atomicError
}

func newContext(sampleRate int, channelCount int, format mux.Format, bufferSizeInBytes int, applicationName string) (*context, chan struct{}, error) {
	ctx := &context{
		mux:   mux.New(sampleRate, channelCount, format),
		ready: make(chan struct{}),
	}
	// Initializing a driver might take some time, so do it asynchronously.
	// PulseAudio is the default; if no server is reachable, fall back to ALSA.
	go func() {
		defer close(ctx.ready)

		pc, err0 := newPulseContext(sampleRate, channelCount, ctx.mux, bufferSizeInBytes, applicationName)
		if err0 == nil {
			ctx.startBackend(pc)
			return
		}

		if newALSAContext == nil {
			ctx.err.Join(err0)
			return
		}

		ac, err1 := newALSAContext(sampleRate, channelCount, ctx.mux, bufferSizeInBytes)
		if err1 == nil {
			ctx.startBackend(ac)
			return
		}

		ctx.err.Join(fmt.Errorf("oto: initialization failed: PulseAudio: %w; ALSA: %w", err0, err1))
	}()

	return ctx, ctx.ready, nil
}

// startBackend adopts and starts a backend. A suspension requested in the meantime is applied
// before the start, so that the backend does not consume the players' audio.
func (c *context) startBackend(backend unixBackend) {
	c.setBackend(backend)
	// Do not hold m here, as Start might block.
	backend.Start()
}

func (c *context) setBackend(backend unixBackend) {
	c.m.Lock()
	defer c.m.Unlock()

	c.backend = backend
	if c.suspended {
		c.err.Join(backend.Suspend())
	}
}

// Suspend and Resume do not wait for the initialization, which might never finish.
// Until a backend is set, they only record the requested state for setBackend.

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

	if c.backend != nil {
		return c.backend.Err()
	}
	return nil
}
