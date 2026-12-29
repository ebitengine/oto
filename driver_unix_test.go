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
	"bytes"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ebitengine/oto/v3/internal/mux"
)

// fakeUnixBackend reads the mux as soon as it is started and not suspended, as the actual backends do.
type fakeUnixBackend struct {
	mux *mux.Mux

	// onStart is called at the beginning of Start.
	onStart func()

	started   bool
	suspended bool
	m         sync.Mutex
}

func (b *fakeUnixBackend) Start() {
	b.onStart()

	b.m.Lock()
	defer b.m.Unlock()

	b.started = true
	b.readMux()
}

func (b *fakeUnixBackend) Suspend() error {
	b.m.Lock()
	defer b.m.Unlock()

	b.suspended = true
	return nil
}

func (b *fakeUnixBackend) Resume() error {
	b.m.Lock()
	defer b.m.Unlock()

	b.suspended = false
	b.readMux()
	return nil
}

func (b *fakeUnixBackend) Err() error {
	return nil
}

// readMux must be called with the mutex m locked.
func (b *fakeUnixBackend) readMux() {
	if b.started && !b.suspended {
		b.mux.ReadFloat32s(make([]float32, 4096))
	}
}

// newBufferedPlayer plays size bytes of silence on m, once all of them are buffered.
func newBufferedPlayer(t *testing.T, m *mux.Mux, size int) *mux.Player {
	t.Helper()

	p := m.NewPlayer(bytes.NewReader(make([]byte, size)))
	p.Play()
	for deadline := time.Now().Add(5 * time.Second); p.BufferedSize() != size; {
		if time.Now().After(deadline) {
			t.Fatalf("the player buffered %d bytes; want %d", p.BufferedSize(), size)
		}
		time.Sleep(time.Millisecond)
	}
	return p
}

// Issue #337
func TestSuspendResumeDuringInitialization(t *testing.T) {
	for _, tt := range []struct {
		name string
		// start says that the initialization is held in the backend's Start, not in its creation.
		start  bool
		resume bool
	}{
		{name: "Suspend"},
		{name: "SuspendAndResume", resume: true},
		{name: "SuspendInStart", start: true},
		{name: "SuspendAndResumeInStart", start: true, resume: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Make PulseAudio fail, and keep the ALSA initialization from finishing until released.
			t.Setenv("PULSE_SERVER", "unix:"+filepath.Join(t.TempDir(), "nonexistent"))
			held := make(chan struct{})
			release := make(chan struct{})
			hold := func() {
				close(held)
				<-release
			}
			orig := newALSAContext
			t.Cleanup(func() {
				newALSAContext = orig
			})
			newALSAContext = func(_, _ int, mux *mux.Mux, _ int) (unixBackend, error) {
				if tt.start {
					return &fakeUnixBackend{mux: mux, onStart: hold}, nil
				}
				hold()
				return &fakeUnixBackend{mux: mux, onStart: func() {}}, nil
			}

			ctx, ready, err := newContext(48000, 2, mux.FormatFloat32LE, 0, "")
			if err != nil {
				t.Fatal(err)
			}
			defer ctx.mux.Stop()
			// Let the initialization finish before newALSAContext is restored.
			finish := sync.OnceFunc(func() {
				close(release)
				<-ready
			})
			defer finish()
			select {
			case <-held:
			case <-time.After(5 * time.Second):
				t.Fatal("the initialization did not reach the backend")
			}

			done := make(chan error, 1)
			go func() {
				err := ctx.Suspend()
				if err == nil && tt.resume {
					err = ctx.Resume()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Suspend or Resume blocked while the initialization had not finished")
			}

			const size = 3840
			p := newBufferedPlayer(t, ctx.mux, size)
			finish()

			if !tt.resume {
				if got, want := p.BufferedSize(), size; got != want {
					t.Errorf("BufferedSize after the initialization while suspended: got %d, want %d", got, want)
				}
				if err := ctx.Resume(); err != nil {
					t.Fatal(err)
				}
			}
			if got, want := p.BufferedSize(), 0; got != want {
				t.Errorf("BufferedSize after Resume: got %d, want %d", got, want)
			}
		})
	}
}

// PulseAudio starts a stream only after it gets enough data, so a stream suspended before it starts needs silence.
func TestPulseReadWhileSuspendedBeforeStart(t *testing.T) {
	m := mux.New(48000, 2, mux.FormatFloat32LE)
	defer m.Stop()

	const size = 3840
	p := newBufferedPlayer(t, m, size)

	c := &pulseContext{
		cond:      sync.NewCond(&sync.Mutex{}),
		mux:       m,
		suspended: true,
	}
	buf := slices.Repeat([]float32{1}, size/4)
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := c.read(buf)
		done <- result{n: n, err: err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if got, want := r.n, len(buf); got != want {
			t.Errorf("read samples: got %d, want %d", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read blocked before the stream started")
	}
	if slices.ContainsFunc(buf, func(v float32) bool { return v != 0 }) {
		t.Error("read did not fill the buffer with silence")
	}
	if got, want := p.BufferedSize(), size; got != want {
		t.Errorf("BufferedSize: got %d, want %d", got, want)
	}
}
