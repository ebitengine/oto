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

package oto_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/ebitengine/oto/v3"
)

// Suspend and Resume return before the audio device is actually paused or resumed,
// but the requested state must be recorded in the caller's program order.
func TestSuspendResumeOrder(t *testing.T) {
	t.Cleanup(func() {
		if err := theContext.Resume(); err != nil {
			t.Error(err)
		}
	})

	if err := theContext.Suspend(); err != nil {
		t.Fatal(err)
	}
	if got, want := theContext.SuspendRequestedForTesting(), true; got != want {
		t.Errorf("suspend requested after Suspend: got %t, want %t", got, want)
	}

	if err := theContext.Resume(); err != nil {
		t.Fatal(err)
	}
	if got, want := theContext.SuspendRequestedForTesting(), false; got != want {
		t.Errorf("suspend requested after Suspend and Resume: got %t, want %t", got, want)
	}
}

// While playing, UnplayedSize counts the data sent to the audio device and not played yet.
func TestUnplayedSizeCountsWhatIsSent(t *testing.T) {
	// Five seconds of silence, which keeps playing throughout the test.
	p := theContext.NewPlayer(bytes.NewReader(make([]byte, 5*48000*2*4)))
	p.Play()
	defer p.Pause()

	deadline := time.Now().Add(5 * time.Second)
	for {
		// BufferedSize is taken first: the data mixed in between counts in UnplayedSize only while the driver
		// reports that it is not played yet.
		buffered := p.BufferedSize()
		unplayed := p.UnplayedSize()
		if unplayed > buffered {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("UnplayedSize() = %d; want more than BufferedSize(), %d", unplayed, buffered)
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func TestChannelLabels(t *testing.T) {
	for n := 3; n <= 8; n++ {
		labels := oto.ChannelLabels[n]
		if len(labels) != n {
			t.Errorf("%d channels: got %d labels", n, len(labels))
		}
		seen := map[uint32]bool{}
		for i, label := range labels {
			if label == 0 || seen[label] {
				t.Errorf("%d channels: label %d is unused or repeated: %d", n, i, label)
			}
			seen[label] = true
		}
	}
}
