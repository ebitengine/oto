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

package oto

import (
	"bytes"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ebitengine/oto/v3/internal/mux"
)

// Issue #342
func TestSuspendResumeDuringInitialization(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*context) error
	}{
		{"Suspend", (*context).Suspend},
		{"Resume", (*context).Resume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := &context{ready: make(chan struct{})}
				defer close(ctx.ready)
				done := make(chan error, 1)
				go func() { done <- tc.call(ctx) }()
				synctest.Wait()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("blocked waiting for the audio device")
				}
			})
		})
	}
}

// Read just one frame at startup using the WinMM backend's suspension state.
// No device is needed.
type testWindowsBackend struct {
	winmmContext
}

func (b *testWindowsBackend) run() {
	b.waitUntilResumed()
	b.mux.ReadFloat32s(make([]float32, 2))
}

func TestFirstReadAfterEarlySuspend(t *testing.T) {
	t.Run("Suspend", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			testFirstReadAfterEarlySuspend(t, false)
		})
	})
	t.Run("SuspendAndResume", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			testFirstReadAfterEarlySuspend(t, true)
		})
	})
}

func testFirstReadAfterEarlySuspend(t *testing.T, resumeBeforeReady bool) {
	ctx := &context{
		mux:   mux.New(48000, 2, mux.FormatFloat32LE),
		ready: make(chan struct{}),
	}
	defer func() {
		ctx.mux.Stop()
		// Allow the mux loop to finish its sleep in the synctest bubble.
		time.Sleep(time.Second)
	}()
	if err := ctx.Suspend(); err != nil {
		t.Fatal(err)
	}

	const size = 8 // One stereo frame.
	p := ctx.mux.NewPlayer(bytes.NewReader(make([]byte, size)))
	defer p.Close()
	p.SetBufferSize(size)
	p.Play()
	synctest.Wait()
	if got := p.BufferedSize(); got != size {
		t.Fatalf("buffered %d bytes before initialization, want %d", got, size)
	}

	if resumeBeforeReady {
		if err := ctx.Resume(); err != nil {
			t.Fatal(err)
		}
	}

	b := &testWindowsBackend{}
	b.mux = ctx.mux
	b.suspendedCond = sync.NewCond(&sync.Mutex{})
	ctx.startBackend(b)
	close(ctx.ready)
	synctest.Wait()
	if !resumeBeforeReady {
		if got := p.BufferedSize(); got != size {
			t.Errorf("buffered %d bytes while suspended, want %d", got, size)
		}
		if err := ctx.Resume(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
	}
	if got := p.BufferedSize(); got != 0 {
		t.Errorf("buffered %d bytes after resume, want 0", got)
	}
}
