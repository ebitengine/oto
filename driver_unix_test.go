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
	"path/filepath"
	"testing"
	"time"

	"github.com/ebitengine/oto/v3/internal/mux"
)

type fakeUnixBackend struct {
	suspended bool
}

func (b *fakeUnixBackend) Suspend() error {
	b.suspended = true
	return nil
}

func (b *fakeUnixBackend) Resume() error {
	b.suspended = false
	return nil
}

func (b *fakeUnixBackend) Err() error {
	return nil
}

// Issue #337
func TestSuspendResumeDuringInitialization(t *testing.T) {
	for _, tt := range []struct {
		name   string
		resume bool
	}{
		{name: "Suspend"},
		{name: "SuspendAndResume", resume: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Make PulseAudio fail, and keep the ALSA initialization from finishing until released.
			t.Setenv("PULSE_SERVER", "unix:"+filepath.Join(t.TempDir(), "nonexistent"))
			backend := &fakeUnixBackend{}
			release := make(chan struct{})
			orig := newALSAContext
			t.Cleanup(func() {
				newALSAContext = orig
			})
			newALSAContext = func(int, int, *mux.Mux, int) (unixBackend, error) {
				<-release
				return backend, nil
			}

			ctx, ready, err := newContext(48000, 2, mux.FormatFloat32LE, 0, "")
			if err != nil {
				t.Fatal(err)
			}
			defer ctx.mux.Stop()
			// Let the initialization finish before newALSAContext is restored.
			defer func() {
				<-ready
			}()
			defer close(release)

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

			release <- struct{}{}
			<-ready

			if got, want := backend.suspended, !tt.resume; got != want {
				t.Errorf("backend suspended after the initialization: got %t, want %t", got, want)
			}
		})
	}
}
