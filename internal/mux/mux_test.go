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

package mux_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ebitengine/oto/v3/internal/mux"
)

// newPlayer creates a player on m and closes it when the test finishes.
//
// A player must be kept reachable while it is expected to play.
// An unreachable player is closed by a runtime cleanup registered in NewPlayer,
// and a closed player is silently removed from the mux.
// The function registered by Cleanup keeps p reachable until the test finishes.
func newPlayer(t *testing.T, m *mux.Mux, src io.Reader) *mux.Player {
	t.Helper()

	p := m.NewPlayer(src)
	t.Cleanup(func() {
		_ = p.Close()
	})
	return p
}

// blockingReader is a source that never returns from Read until unblock is closed.
type blockingReader struct {
	unblock chan struct{}
}

func (r *blockingReader) Read(buf []byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

func (r *blockingReader) Seek(offset int64, whence int) (int64, error) {
	return 0, nil
}

func newBlockingPlayer(t *testing.T) *mux.Player {
	t.Helper()

	r := &blockingReader{
		unblock: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(r.unblock)
	})
	return newPlayer(t, mux.New(48000, 2, mux.FormatSignedInt16LE), r)
}

// Issue #270
func TestPlayDoesNotBlockOnSource(t *testing.T) {
	p := newBlockingPlayer(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Play()
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Play blocked on reading the source")
	}
}

// Issue #270
func TestBufferIsFilledAfterPlay(t *testing.T) {
	const bufferSize = 4096

	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	p := newPlayer(t, m, bytes.NewReader(make([]byte, 2*bufferSize)))
	p.SetBufferSize(bufferSize)
	p.Play()

	deadline := time.Now().Add(time.Second)
	for p.BufferedSize() < bufferSize {
		if time.Now().After(deadline) {
			t.Fatalf("the buffer was not filled: got %d; want %d", p.BufferedSize(), bufferSize)
		}
		time.Sleep(time.Millisecond)
	}
}

// gatedReader is a source whose Read does not return until gate is closed.
// Read fails after Close is called.
type gatedReader struct {
	gate      chan struct{}
	began     chan struct{}
	beganOnce sync.Once
	reads     atomic.Int64

	m      sync.Mutex
	closed bool
}

func (r *gatedReader) Read(buf []byte) (int, error) {
	r.reads.Add(1)
	r.beganOnce.Do(func() {
		close(r.began)
	})
	<-r.gate

	r.m.Lock()
	defer r.m.Unlock()
	if r.closed {
		return 0, errors.New("gatedReader: read after close")
	}
	for i := range buf {
		buf[i] = 0
	}
	return len(buf), nil
}

func (r *gatedReader) Seek(offset int64, whence int) (int64, error) {
	return 0, nil
}

func (r *gatedReader) Close() error {
	r.m.Lock()
	defer r.m.Unlock()
	r.closed = true
	return nil
}

// rampReader is a source that produces an incrementing byte sequence.
type rampReader struct {
	m   sync.Mutex
	pos int
}

func (r *rampReader) Read(buf []byte) (int, error) {
	r.m.Lock()
	defer r.m.Unlock()
	for i := range buf {
		buf[i] = byte(r.pos + i)
	}
	r.pos += len(buf)
	return len(buf), nil
}

func (r *rampReader) position() int {
	r.m.Lock()
	defer r.m.Unlock()
	return r.pos
}

// Issue #288
func TestClosingSourceWhilePausedCausesError(t *testing.T) {
	src := &gatedReader{
		gate:  make(chan struct{}),
		began: make(chan struct{}),
	}
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	p := newPlayer(t, m, src)
	p.Play()

	// Wait until a read from the source is in flight.
	<-src.began

	// Pause does not stop the in-flight read.
	p.Pause()
	_ = src.Close()
	close(src.gate)

	// The in-flight read fails as the source is already closed, and the player gets the error.
	deadline := time.Now().Add(time.Second)
	for p.Err() == nil {
		if time.Now().After(deadline) {
			t.Error("Err did not return an error after the source was closed while paused")
			break
		}
		time.Sleep(time.Millisecond)
	}
}

// Issue #290
func TestPauseAndStopReadingKeepsOngoingReadResult(t *testing.T) {
	src := &gatedReader{
		gate:  make(chan struct{}),
		began: make(chan struct{}),
	}
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	p := newPlayer(t, m, src)
	p.Play()

	// Wait until a read from the source is in flight.
	<-src.began

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.PauseAndStopReading()
	}()

	select {
	case <-done:
		t.Fatal("PauseAndStopReading returned while a read from the source was in flight")
	case <-time.After(100 * time.Millisecond):
	}

	// Let the ongoing read finish. PauseAndStopReading should return soon.
	close(src.gate)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("PauseAndStopReading did not return after the ongoing read finished")
	}

	if p.BufferedSize() == 0 {
		t.Error("the result of the ongoing read was discarded")
	}

	// After PauseAndStopReading, the source must not be read until Play is called.
	reads := src.reads.Load()
	time.Sleep(100 * time.Millisecond)
	if got := src.reads.Load(); got != reads {
		t.Errorf("the source was read after PauseAndStopReading: got %d reads; want %d", got, reads)
	}
	if err := p.Err(); err != nil {
		t.Errorf("Err after PauseAndStopReading: got %v; want nil", err)
	}

	// The player must be reusable after PauseAndStopReading.
	// Consume the buffered data to make room for a new read.
	p.Play()
	m.ReadFloat32s(make([]float32, 4096))
	deadline := time.Now().Add(time.Second)
	for src.reads.Load() == reads {
		if time.Now().After(deadline) {
			t.Error("the source was not read after Play following PauseAndStopReading")
			break
		}
		time.Sleep(time.Millisecond)
	}
}

// Issue #290
func TestPauseAndStopReadingDoesNotLoseData(t *testing.T) {
	const bufferSize = 1024

	src := &rampReader{}
	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, src)
	p.SetBufferSize(bufferSize)
	p.Play()

	// readPlayedBytes reads the data that the player has already buffered,
	// and converts it back to the original byte values.
	readPlayedBytes := func(max int) []byte {
		n := min(p.BufferedSize(), max)
		if n == 0 {
			return nil
		}
		buf := make([]float32, n)
		m.ReadFloat32s(buf)
		bs := make([]byte, n)
		for i, v := range buf {
			bs[i] = byte(int(v*(1<<7)) + (1 << 7))
		}
		return bs
	}

	var played []byte
	deadline := time.Now().Add(time.Second)
	for len(played) < bufferSize {
		if time.Now().After(deadline) {
			t.Fatalf("the player did not play enough data: got %d bytes; want %d", len(played), bufferSize)
		}
		played = append(played, readPlayedBytes(64)...)
		time.Sleep(time.Millisecond)
	}

	p.PauseAndStopReading()

	buffered := p.BufferedSize()
	if buffered == 0 {
		t.Error("PauseAndStopReading dropped the buffered data")
	}

	// The source must not be read, and the buffer must be kept, while the player is stopped.
	pos := src.position()
	time.Sleep(100 * time.Millisecond)
	if got := src.position(); got != pos {
		t.Errorf("the source was read after PauseAndStopReading: got position %d; want %d", got, pos)
	}
	if got := p.BufferedSize(); got != buffered {
		t.Errorf("BufferedSize after PauseAndStopReading: got %d; want %d", got, buffered)
	}

	p.Play()

	deadline = time.Now().Add(time.Second)
	for len(played) < 4*bufferSize {
		if time.Now().After(deadline) {
			t.Fatalf("the player did not play enough data after resuming: got %d bytes; want %d", len(played), 4*bufferSize)
		}
		played = append(played, readPlayedBytes(64)...)
		time.Sleep(time.Millisecond)
	}

	// The played data must be continuous. No byte read from the source may be skipped.
	for i, b := range played {
		if b != byte(i) {
			t.Fatalf("played[%d]: got %d; want %d (%d bytes were lost around here)", i, b, byte(i), int(b)-i)
		}
	}
}

// Issue #290
func TestClosingSourceAfterPauseAndStopReadingIsSafe(t *testing.T) {
	src := &gatedReader{
		gate:  make(chan struct{}),
		began: make(chan struct{}),
	}
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	p := newPlayer(t, m, src)
	p.Play()

	// Wait until a read from the source is in flight.
	<-src.began

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.PauseAndStopReading()
	}()

	// Let the ongoing read finish so that PauseAndStopReading can return.
	close(src.gate)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("PauseAndStopReading did not return after the ongoing read finished")
	}

	_ = src.Close()
	reads := src.reads.Load()

	// Consume the mux's buffer to prompt it to read the source again.
	m.ReadFloat32s(make([]float32, 256))
	time.Sleep(100 * time.Millisecond)

	if got := src.reads.Load(); got != reads {
		t.Errorf("the source was read after PauseAndStopReading: got %d reads; want %d", got, reads)
	}
	if err := p.Err(); err != nil {
		t.Errorf("Err after closing the source following PauseAndStopReading: got %v; want nil", err)
	}
}

func TestResetClearsBuffer(t *testing.T) {
	const bufferSize = 1024

	src := &rampReader{}
	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, src)
	p.SetBufferSize(bufferSize)
	p.Play()

	deadline := time.Now().Add(time.Second)
	for p.BufferedSize() < bufferSize {
		if time.Now().After(deadline) {
			t.Fatalf("the buffer was not filled: got %d; want %d", p.BufferedSize(), bufferSize)
		}
		time.Sleep(time.Millisecond)
	}

	p.Reset()

	if got := p.BufferedSize(); got != 0 {
		t.Errorf("BufferedSize after Reset: got %d; want 0", got)
	}
}

// Issue #290
func TestSeekDiscardsOngoingReadResult(t *testing.T) {
	src := &gatedReader{
		gate:  make(chan struct{}),
		began: make(chan struct{}),
	}
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	p := newPlayer(t, m, src)
	p.Play()

	// Wait until a read from the source is in flight.
	<-src.began

	// Pause so that playing does not resume after seeking.
	p.Pause()

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := p.Seek(0, io.SeekStart); err != nil {
			t.Error(err)
		}
	}()

	// Let the ongoing read finish so that Seek can return.
	close(src.gate)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Seek did not return after the ongoing read finished")
	}

	// The ongoing read is data at the old position and must be discarded.
	time.Sleep(100 * time.Millisecond)
	if got := p.BufferedSize(); got != 0 {
		t.Errorf("BufferedSize after Seek: got %d; want 0", got)
	}
}

// seekingReader is a source that reports whether Seek was called while Read was in flight.
// Read blocks until gate is closed, except for the optional initial read.
type seekingReader struct {
	readBeforeBlocking bool
	seekBegan          chan struct{}
	seekGate           chan struct{}
	gate               chan struct{}
	began              chan struct{}
	beganOnce          sync.Once

	reading    atomic.Bool
	overlapped atomic.Bool
}

func (r *seekingReader) Read(buf []byte) (int, error) {
	r.reading.Store(true)
	defer r.reading.Store(false)

	if r.readBeforeBlocking {
		r.readBeforeBlocking = false
	} else {
		r.beganOnce.Do(func() {
			close(r.began)
		})
		<-r.gate
	}

	for i := range buf {
		buf[i] = 0
	}
	return len(buf), nil
}

func (r *seekingReader) Seek(offset int64, whence int) (int64, error) {
	if r.reading.Load() {
		r.overlapped.Store(true)
	}
	if r.seekBegan != nil {
		close(r.seekBegan)
		<-r.seekGate
	}
	return 0, nil
}

// Issue #290
func TestSeekWaitsForOngoingRead(t *testing.T) {
	src := &seekingReader{
		gate:  make(chan struct{}),
		began: make(chan struct{}),
	}
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	p := m.NewPlayer(src)
	p.Play()

	// Wait until a read from the source is in flight.
	<-src.began

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := p.Seek(0, io.SeekStart); err != nil {
			t.Error(err)
		}
	}()

	select {
	case <-done:
		t.Fatal("Seek returned while a read from the source was in flight")
	case <-time.After(100 * time.Millisecond):
	}

	// Let the ongoing read finish. Seek should return soon.
	close(src.gate)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Seek did not return after the ongoing read finished")
	}

	// The source must not be sought and read at the same time.
	if src.overlapped.Load() {
		t.Error("the source was sought while a read from the source was in flight")
	}
}

// constReader is a source that produces a constant byte value.
type constReader struct {
	value byte
}

func (r *constReader) Read(buf []byte) (int, error) {
	for i := range buf {
		buf[i] = r.value
	}
	return len(buf), nil
}

// float32Reader is a source that produces a constant float32 value as FormatFloat32LE data.
type float32Reader struct {
	value float32

	m   sync.Mutex
	pos int
}

func (r *float32Reader) Read(buf []byte) (int, error) {
	r.m.Lock()
	defer r.m.Unlock()
	bits := math.Float32bits(r.value)
	for i := range buf {
		buf[i] = byte(bits >> (8 * ((r.pos + i) % 4)))
	}
	r.pos += len(buf)
	return len(buf), nil
}

// constSample is the float32 value that a player created by newConstPlayer produces at the volume 1.
const constSample = 0.5

// newConstPlayer creates a playing player whose source produces constSample, with the given volume.
func newConstPlayer(t *testing.T, m *mux.Mux, volume float64) *mux.Player {
	t.Helper()

	// (192 - (1 << 7)) / (1 << 7) is constSample.
	p := newPlayer(t, m, &constReader{value: 192})
	// Set the volume before playing so that the volume is not ramped while mixing.
	p.SetVolume(volume)
	p.Play()
	return p
}

func waitForBufferedSize(t *testing.T, p *mux.Player, size int) {
	t.Helper()

	deadline := time.Now().Add(time.Second)
	for p.BufferedSize() < size {
		if time.Now().After(deadline) {
			t.Fatalf("the buffer was not filled: got %d; want %d", p.BufferedSize(), size)
		}
		time.Sleep(time.Millisecond)
	}
}

// Issue #298
func TestUnsignedInt8Samples(t *testing.T) {
	src := make([]byte, 256)
	for i := range src {
		src[i] = byte(i)
	}

	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, bytes.NewReader(src))
	p.Play()
	waitForBufferedSize(t, p, len(src))

	buf := make([]float32, len(src))
	m.ReadFloat32s(buf)
	for i, got := range buf {
		if want := float32(i)/128 - 1; got != want {
			t.Errorf("sample %d: got %v; want %v", i, got, want)
		}
	}
}

func TestInvalidVolumeDoesNotAffectOtherPlayers(t *testing.T) {
	const sampleCount = 256

	// 1e39 is larger than math.MaxFloat32 and becomes +Inf when narrowed to float32.
	for _, volume := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1, 1e39} {
		t.Run(fmt.Sprintf("volume=%v", volume), func(t *testing.T) {
			m := mux.New(48000, 1, mux.FormatUnsignedInt8)
			p0 := newConstPlayer(t, m, 1)
			p1 := newConstPlayer(t, m, volume)

			if got, want := p1.Volume(), 0.0; got != want {
				t.Errorf("Volume after SetVolume(%v): got %v; want %v", volume, got, want)
			}

			waitForBufferedSize(t, p0, sampleCount)
			waitForBufferedSize(t, p1, sampleCount)

			buf := make([]float32, sampleCount)
			m.ReadFloat32s(buf)

			// Only p0 contributes to the mixed samples.
			for i, got := range buf {
				if want := float32(constSample); got != want {
					t.Fatalf("buf[%d]: got %v; want %v", i, got, want)
				}
			}
		})
	}
}

func TestInvalidVolumeWhilePlayingIsRecoverable(t *testing.T) {
	const sampleCount = 256

	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newConstPlayer(t, m, 1)

	p.SetVolume(math.NaN())

	// The volume is ramped from the volume before, and the samples must stay finite meanwhile.
	buf := make([]float32, sampleCount)
	for range 2 {
		waitForBufferedSize(t, p, sampleCount)
		m.ReadFloat32s(buf)
		for i, got := range buf {
			if math.IsNaN(float64(got)) {
				t.Fatalf("buf[%d] with a NaN volume: got NaN; want a finite value", i)
			}
		}
	}

	// The player must be audible again after a valid volume is set.
	p.SetVolume(1)
	var sum float32
	for range 2 {
		waitForBufferedSize(t, p, sampleCount)
		m.ReadFloat32s(buf)
		for i, got := range buf {
			if math.IsNaN(float64(got)) {
				t.Fatalf("buf[%d] after restoring the volume: got NaN; want a finite value", i)
			}
			sum += got
		}
	}
	if sum == 0 {
		t.Error("the player stayed silent after a valid volume was set again")
	}
}

// signedInt16LEBytes returns the little-endian 16-bit representation of the given values.
func signedInt16LEBytes(values ...int16) []byte {
	bs := make([]byte, 0, 2*len(values))
	for _, v := range values {
		bs = append(bs, byte(v), byte(v>>8))
	}
	return bs
}

// A volume ramp must not be dropped when only one frame is buffered.
// With an integer division for the ramp denominator, a buffer with fewer
// samples than the channel count made the whole ramp NaN, silencing the player.
func TestVolumeRampWithOneFrameDoesNotSilence(t *testing.T) {
	const half = 1 << 14
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	p := newPlayer(t, m, bytes.NewReader(signedInt16LEBytes(half, half)))
	p.Play()
	waitForBufferedSize(t, p, 4)
	p.SetVolume(0.5)

	buf := make([]float32, 2)
	m.ReadFloat32s(buf)
	// The first (and only) frame uses the previous volume, 1.
	for i, got := range buf {
		if got != 0.5 {
			t.Errorf("sample %d: got %v; want 0.5", i, got)
		}
	}
}

func TestVolumeLargerThanOneAmplifies(t *testing.T) {
	const sampleCount = 256

	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newConstPlayer(t, m, 2)
	waitForBufferedSize(t, p, sampleCount)

	buf := make([]float32, sampleCount)
	m.ReadFloat32s(buf)
	for i, got := range buf {
		if want := float32(2 * constSample); got != want {
			t.Fatalf("buf[%d]: got %v; want %v", i, got, want)
		}
	}
}

func TestNonFiniteSourceSampleDoesNotAffectOtherPlayers(t *testing.T) {
	const sampleCount = 256

	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		t.Run(fmt.Sprintf("sample=%v", value), func(t *testing.T) {
			m := mux.New(48000, 1, mux.FormatFloat32LE)
			p0 := newPlayer(t, m, &float32Reader{value: constSample})
			p0.Play()
			p1 := newPlayer(t, m, &float32Reader{value: float32(value)})
			p1.Play()

			byteLength := mux.FormatFloat32LE.ByteLength()
			waitForBufferedSize(t, p0, sampleCount*byteLength)
			waitForBufferedSize(t, p1, sampleCount*byteLength)

			buf := make([]float32, sampleCount)
			m.ReadFloat32s(buf)

			// The non-finite samples are skipped, and only p0 contributes to the mixed samples.
			for i, got := range buf {
				if want := float32(constSample); got != want {
					t.Fatalf("buf[%d]: got %v; want %v", i, got, want)
				}
			}
		})
	}
}

func TestMixedSamplesStayFinite(t *testing.T) {
	const sampleCount = 256

	// Each player alone is within the float32 range, but their sum is not.
	m := mux.New(48000, 1, mux.FormatFloat32LE)
	var players []*mux.Player
	for range 2 {
		p := newPlayer(t, m, &float32Reader{value: 1})
		p.SetVolume(3e38)
		p.Play()
		players = append(players, p)
	}

	byteLength := mux.FormatFloat32LE.ByteLength()
	for _, p := range players {
		waitForBufferedSize(t, p, sampleCount*byteLength)
	}

	buf := make([]float32, sampleCount)
	m.ReadFloat32s(buf)

	for i, got := range buf {
		if math.IsNaN(float64(got)) || math.IsInf(float64(got), 0) {
			t.Fatalf("buf[%d]: got %v; want a finite value", i, got)
		}
		if got == 0 {
			t.Fatalf("buf[%d]: got 0; want a non-zero value", i)
		}
	}
}

// emptyReader keeps the player active without filling its buffer or reaching EOF.
type emptyReader struct{}

func (*emptyReader) Read([]byte) (int, error) {
	return 0, nil
}

func (*emptyReader) Seek(int64, int) (int64, error) {
	return 0, nil
}

func TestPlayerRegistration(t *testing.T) {
	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, &emptyReader{})
	for _, tt := range []struct {
		name       string
		run        func()
		playing    bool
		registered bool
	}{
		{
			name: "new",
			run:  func() {},
		},
		{
			name:       "play",
			run:        p.Play,
			playing:    true,
			registered: true,
		},
		{
			name:       "pause",
			run:        p.Pause,
			registered: true,
		},
		{
			name: "stop",
			run:  p.PauseAndStopReading,
		},
		{
			name:       "resume",
			run:        p.Play,
			playing:    true,
			registered: true,
		},
		{
			name: "seek",
			run: func() {
				if _, err := p.Seek(0, io.SeekStart); err != nil {
					t.Fatal(err)
				}
			},
			playing:    true,
			registered: true,
		},
		{
			name: "reset",
			run:  p.Reset,
		},
		{
			name:       "replay",
			run:        p.Play,
			playing:    true,
			registered: true,
		},
		{
			name: "close",
			run: func() {
				_ = p.Close()
			},
		},
		{
			name: "play closed",
			run:  p.Play,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.run()
			if got := p.IsPlaying(); got != tt.playing {
				t.Errorf("IsPlaying: got %v; want %v", got, tt.playing)
			}
			if got := p.IsRegistered(); got != tt.registered {
				t.Errorf("IsRegistered: got %v; want %v", got, tt.registered)
			}
		})
	}
}

func TestConcurrentPlayerRegistration(t *testing.T) {
	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	for _, action := range []string{"stop", "reset", "seek", "close"} {
		t.Run(action, func(t *testing.T) {
			for i := range 3000 {
				p := m.NewPlayer(&emptyReader{})
				p.Play()
				if action == "close" {
					p.Pause()
				}
				var wg sync.WaitGroup
				start := make(chan struct{})
				wg.Go(func() {
					<-start
					switch action {
					case "stop":
						p.PauseAndStopReading()
					case "reset":
						p.Reset()
					case "seek":
						if _, err := p.Seek(0, io.SeekStart); err != nil {
							t.Error(err)
						}
					case "close":
						_ = p.Close()
					}
				})
				wg.Go(func() {
					<-start
					p.Play()
				})
				close(start)
				wg.Wait()
				p.Play()
				playing, registered := p.IsPlaying(), p.IsRegistered()
				_ = p.Close()
				want := action != "close"
				if playing != want || registered != want {
					t.Fatalf("iteration %d: playing=%v, registered=%v; want both %v", i, playing, registered, want)
				}
			}
		})
	}
}

func TestSourceErrorUnregistersPlayer(t *testing.T) {
	errSource := errors.New("source failed")
	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, &errorReader{err: errSource})
	p.Play()
	deadline := time.Now().Add(time.Second)
	for p.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the source error was not reported")
		}
		time.Sleep(time.Millisecond)
	}
	if err := p.Err(); !errors.Is(err, errSource) {
		t.Fatalf("Err: got %v; want %v", err, errSource)
	}
	p.Play()
	if p.IsPlaying() || p.IsRegistered() {
		t.Fatal("a player with a source error stayed playing or registered")
	}
}

func TestSourceErrorAfterDataPlaysData(t *testing.T) {
	errSource := errors.New("source failed")
	src := make([]byte, 256)
	for i := range src {
		src[i] = byte(i)
	}

	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, &errorReader{
		data: src,
		err:  errSource,
	})
	p.Play()
	waitForBufferedSize(t, p, len(src))

	if got, want := p.BufferedSize(), len(src); got != want {
		t.Errorf("BufferedSize: got %d; want %d", got, want)
	}
	if err := p.Err(); err != nil {
		t.Errorf("Err before the data is played: got %v; want nil", err)
	}

	buf := make([]float32, len(src))
	m.ReadFloat32s(buf)
	for i, got := range buf {
		if want := float32(i)/128 - 1; got != want {
			t.Errorf("sample %d: got %v; want %v", i, got, want)
		}
	}
	if got := p.BufferedSize(); got != 0 {
		t.Errorf("BufferedSize after the data is played: got %d; want 0", got)
	}
	if err := p.Err(); !errors.Is(err, errSource) {
		t.Errorf("Err after the data is played: got %v; want %v", err, errSource)
	}
	if p.IsPlaying() || p.IsRegistered() {
		t.Error("a player with a source error stayed playing or registered")
	}
}

func TestDiscardingBufferReportsSourceError(t *testing.T) {
	errSource := errors.New("source failed")
	for _, tt := range []struct {
		name    string
		discard func(p *mux.Player) error
	}{
		{
			name: "seek",
			discard: func(p *mux.Player) error {
				_, err := p.Seek(0, io.SeekStart)
				return err
			},
		},
		{
			name: "reset",
			discard: func(p *mux.Player) error {
				p.Reset()
				return nil
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := mux.New(48000, 1, mux.FormatUnsignedInt8)
			p := newPlayer(t, m, &errorReader{
				data: make([]byte, 256),
				err:  errSource,
			})
			p.Play()
			waitForBufferedSize(t, p, 256)

			if err := tt.discard(p); err != nil {
				t.Fatal(err)
			}
			if err := p.Err(); !errors.Is(err, errSource) {
				t.Errorf("Err: got %v; want %v", err, errSource)
			}
			if p.IsPlaying() || p.IsRegistered() {
				t.Error("a player with a source error stayed playing or registered")
			}
		})
	}
}

// errorReader is a source that returns data together with err, and then keeps returning err.
type errorReader struct {
	data []byte
	err  error
}

func (r *errorReader) Read(buf []byte) (int, error) {
	n := copy(buf, r.data)
	r.data = r.data[n:]
	return n, r.err
}

func (r *errorReader) Seek(int64, int) (int64, error) {
	return 0, nil
}

func TestPartialSampleAtEOFStopsPlayer(t *testing.T) {
	m := mux.New(48000, 1, mux.FormatSignedInt16LE)
	p := newPlayer(t, m, bytes.NewReader(make([]byte, 3)))
	p.Play()
	waitForBufferedSize(t, p, 3)

	m.ReadFloat32s(make([]float32, 1))

	deadline := time.Now().Add(time.Second)
	for (p.IsPlaying() || p.IsRegistered()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := p.IsPlaying(); got {
		t.Errorf("IsPlaying after EOF: got %v; want false", got)
	}
	if got := p.IsRegistered(); got {
		t.Errorf("IsRegistered after EOF: got %v; want false", got)
	}
}

func TestSeekNonSeekerPreservesBuffer(t *testing.T) {
	for _, playing := range []bool{false, true} {
		t.Run(fmt.Sprintf("playing=%t", playing), func(t *testing.T) {
			src := []byte{0, 64, 128, 192, 255}
			m := mux.New(48000, 1, mux.FormatUnsignedInt8)
			p := newPlayer(t, m, bytes.NewBuffer(src))
			p.Play()
			waitForBufferedSize(t, p, len(src))
			if !playing {
				p.PauseAndStopReading()
			}
			if _, err := p.Seek(0, io.SeekStart); err == nil {
				t.Fatal("Seek on a non-seekable source succeeded")
			}
			if got := p.BufferedSize(); got != len(src) {
				t.Fatalf("BufferedSize after failed Seek: got %d; want %d", got, len(src))
			}
			if got := p.IsPlaying(); got != playing {
				t.Fatalf("IsPlaying: got %t; want %t", got, playing)
			}
			p.Play()
			buf := make([]float32, len(src))
			m.ReadFloat32s(buf)
			for i, got := range buf {
				if want := float32(src[i])/128 - 1; got != want {
					t.Errorf("sample %d: got %v; want %v", i, got, want)
				}
			}
		})
	}
}

// blockedSeeker lets tests hold a source Seek without holding the player lock.
type blockedSeeker struct {
	value      byte
	entered    chan struct{}
	release    chan struct{}
	reads      atomic.Int64
	seeks      atomic.Int64
	seeking    atomic.Bool
	overlapped atomic.Bool
}

func (s *blockedSeeker) Read(buf []byte) (int, error) {
	if s.seeking.Load() {
		s.overlapped.Store(true)
	}
	s.reads.Add(1)
	for i := range buf {
		buf[i] = s.value
	}
	return len(buf), nil
}

func (s *blockedSeeker) Seek(int64, int) (int64, error) {
	if s.seeking.Swap(true) {
		s.overlapped.Store(true)
	}
	defer s.seeking.Store(false)
	s.seeks.Add(1)
	s.entered <- struct{}{}
	<-s.release
	return 0, nil
}

func TestSeekDoesNotBlockMixerOrGetters(t *testing.T) {
	src := &blockedSeeker{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	defer m.Stop()
	p := newPlayer(t, m, src)
	// Release the source before test cleanup closes the player, including on failure.
	var release sync.Once
	unblock := func() { release.Do(func() { close(src.release) }) }
	defer unblock()
	p.Play()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := p.Seek(0, io.SeekStart); err != nil {
			t.Error(err)
		}
	}()
	<-src.entered

	mixed := make(chan struct{})
	go func() {
		defer close(mixed)
		p.BufferedSize()
		if !p.IsPlaying() {
			t.Error("Seek exposed a paused state")
		}
		p.Err()
		m.ReadFloat32s(make([]float32, 16))
	}()
	select {
	case <-mixed:
	case <-time.After(time.Second):
		t.Fatal("source Seek blocked the mixer or player getters")
	}
	reads := src.reads.Load()
	time.Sleep(20 * time.Millisecond)
	if got := src.reads.Load(); got != reads {
		t.Errorf("source was read during Seek: got %d reads; want %d", got, reads)
	}
	if src.overlapped.Load() {
		t.Error("source Read and Seek overlapped")
	}
	unblock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Seek did not finish after the source was released")
	}
}

func TestSeekSerializesPlayerControls(t *testing.T) {
	for _, name := range []string{"Play", "Pause", "PauseAndStopReading", "Reset", "Close", "Seek"} {
		t.Run(name, func(t *testing.T) {
			src := &blockedSeeker{
				entered: make(chan struct{}, 2),
				release: make(chan struct{}),
			}
			m := mux.New(48000, 2, mux.FormatSignedInt16LE)
			defer m.Stop()
			p := newPlayer(t, m, src)
			var release sync.Once
			unblock := func() { release.Do(func() { close(src.release) }) }
			defer unblock()
			if name != "Play" {
				p.Play()
			}
			seekDone := make(chan struct{})
			go func() {
				defer close(seekDone)
				if _, err := p.Seek(0, io.SeekStart); err != nil {
					t.Error(err)
				}
			}()
			<-src.entered
			controlDone := make(chan struct{})
			go func() {
				defer close(controlDone)
				switch name {
				case "Play":
					p.Play()
				case "Pause":
					p.Pause()
				case "PauseAndStopReading":
					p.PauseAndStopReading()
				case "Reset":
					p.Reset()
				case "Close":
					if err := p.Close(); err != nil {
						t.Error(err)
					}
				case "Seek":
					if _, err := p.Seek(0, io.SeekStart); err != nil {
						t.Error(err)
					}
				}
			}()
			select {
			case <-controlDone:
				t.Fatal("control completed while source Seek was in flight")
			case <-time.After(20 * time.Millisecond):
			}
			if got := src.seeks.Load(); got != 1 {
				t.Errorf("concurrent Seek reached the source: got %d calls; want 1", got)
			}
			unblock()
			for _, done := range []chan struct{}{seekDone, controlDone} {
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("operation did not finish after source Seek returned")
				}
			}
			wantPlaying := name == "Play" || name == "Seek"
			if got := p.IsPlaying(); got != wantPlaying {
				t.Errorf("IsPlaying: got %v; want %v", got, wantPlaying)
			}
			if src.overlapped.Load() {
				t.Error("source operations overlapped")
			}
		})
	}
}

type failingSeeker struct{}

func (*failingSeeker) Read(buf []byte) (int, error) {
	clear(buf)
	return len(buf), nil
}

func (*failingSeeker) Seek(int64, int) (int64, error) {
	panic("source Seek panic")
}

func TestSeekFailureReleasesPlayer(t *testing.T) {
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	defer m.Stop()
	p := newPlayer(t, m, &failingSeeker{})
	p.Play()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Seek did not panic")
			}
		}()
		_, _ = p.Seek(0, io.SeekStart)
	}()
	if !p.IsPlaying() {
		t.Error("Seek failure changed playing state")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.PauseAndStopReading()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("player control blocked after Seek failure")
	}
}

func TestSeekSerializesControlsWhileWaitingForRead(t *testing.T) {
	src := &seekingReader{
		readBeforeBlocking: true,
		gate:               make(chan struct{}),
		began:              make(chan struct{}),
		seekBegan:          make(chan struct{}),
		seekGate:           make(chan struct{}),
	}
	m := mux.New(48000, 2, mux.FormatSignedInt16LE)
	defer m.Stop()
	p := newPlayer(t, m, src)
	var readRelease, seekRelease sync.Once
	unblockRead := func() { readRelease.Do(func() { close(src.gate) }) }
	unblockSeek := func() { seekRelease.Do(func() { close(src.seekGate) }) }
	defer unblockSeek()
	defer unblockRead()
	p.SetBufferSize(64)
	p.Play()
	waitForBufferedSize(t, p, 64)
	m.ReadFloat32s(make([]float32, 2))
	<-src.began
	seekDone := make(chan struct{})
	go func() {
		defer close(seekDone)
		if _, err := p.Seek(0, io.SeekStart); err != nil {
			t.Error(err)
		}
	}()
	// Seek discards the remaining buffer before waiting for the in-flight Read.
	deadline := time.Now().Add(time.Second)
	for p.BufferedSize() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("Seek did not wait for Read")
		}
		time.Sleep(time.Millisecond)
	}
	if !p.IsPlaying() {
		t.Error("Seek exposed a paused state while waiting for Read")
	}
	paused := make(chan struct{})
	go func() { defer close(paused); p.Pause() }()
	select {
	case <-paused:
		t.Fatal("Pause overtook Seek while Seek was waiting for Read")
	case <-time.After(20 * time.Millisecond):
	}
	unblockRead()
	select {
	case <-src.seekBegan:
	case <-time.After(time.Second):
		t.Fatal("source Seek did not follow Read")
	}
	if got := p.BufferedSize(); got != 0 {
		t.Errorf("old Read result survived Seek: got %d buffered bytes", got)
	}
	unblockSeek()
	for _, done := range []chan struct{}{seekDone, paused} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("operation did not finish after Seek")
		}
	}
	if p.IsPlaying() {
		t.Error("Seek overwrote the following Pause")
	}
	if src.overlapped.Load() {
		t.Error("source Read and Seek overlapped")
	}
}

func TestSourceReadRespectsRemainingBufferSize(t *testing.T) {
	const bufferSize = 64
	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	defer m.Stop()
	p := newPlayer(t, m, &constReader{value: 128})
	p.SetBufferSize(bufferSize)
	p.Play()
	waitForBufferedSize(t, p, bufferSize)
	for _, consumed := range []int{1, 3, 17} {
		m.ReadFloat32s(make([]float32, consumed))
		waitForBufferedSize(t, p, bufferSize)
		if got := p.BufferedSize(); got != bufferSize {
			t.Fatalf("buffer size after consuming %d bytes: got %d; want %d", consumed, got, bufferSize)
		}
	}
}

func TestSeekPreservesVolumeRamp(t *testing.T) {
	src := &blockedSeeker{
		value:   192, // 0.5 in unsigned 8-bit PCM.
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	m := mux.New(48000, 1, mux.FormatUnsignedInt8)
	defer m.Stop()
	p := newPlayer(t, m, src)
	p.SetBufferSize(16)
	p.SetVolume(0.25)
	var release sync.Once
	unblock := func() { release.Do(func() { close(src.release) }) }
	defer unblock()
	p.Play()
	waitForBufferedSize(t, p, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := p.Seek(0, io.SeekStart); err != nil {
			t.Error(err)
		}
	}()
	<-src.entered
	p.SetVolume(0.75)
	buf := make([]float32, 4)
	m.ReadFloat32s(buf)
	for i, got := range buf {
		if got != 0 {
			t.Errorf("sample %d during Seek: got %v; want silence", i, got)
		}
	}
	unblock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Seek did not finish after the source was released")
	}
	waitForBufferedSize(t, p, 16)
	m.ReadFloat32s(buf)
	for i, got := range buf {
		want := float32(0.5 * (0.25 + 0.5*float64(i)/float64(len(buf))))
		if got != want {
			t.Errorf("sample %d after Seek: got %v; want ramped %v", i, got, want)
		}
	}
}

func float32LEFrames(frameCount int, values []float32) []byte {
	bs := make([]byte, 0, 4*frameCount*len(values))
	for range frameCount {
		for _, v := range values {
			b := math.Float32bits(v)
			bs = append(bs, byte(b), byte(b>>8), byte(b>>16), byte(b>>24))
		}
	}
	return bs
}

func TestMultichannelMixKeepsChannelsApart(t *testing.T) {
	const frameCount = 64
	for _, channelCount := range []int{3, 6, 8} {
		t.Run(fmt.Sprintf("channels=%d", channelCount), func(t *testing.T) {
			v0 := make([]float32, channelCount)
			v1 := make([]float32, channelCount)
			for ch := range channelCount {
				v0[ch] = float32(ch+1) / 64
				v1[ch] = -float32(ch+1) / 256
			}

			m := mux.New(48000, channelCount, mux.FormatFloat32LE)
			src0 := float32LEFrames(frameCount, v0)
			src1 := float32LEFrames(frameCount, v1)
			p0 := newPlayer(t, m, bytes.NewReader(src0))
			p1 := newPlayer(t, m, bytes.NewReader(src1))
			p0.Play()
			p1.Play()
			waitForBufferedSize(t, p0, len(src0))
			waitForBufferedSize(t, p1, len(src1))

			buf := make([]float32, frameCount*channelCount)
			m.ReadFloat32s(buf)
			for i, got := range buf {
				ch := i % channelCount
				if want := v0[ch] + v1[ch]; got != want {
					t.Fatalf("frame %d, channel %d: got %v; want %v", i/channelCount, ch, got, want)
				}
			}
		})
	}
}

func TestMultichannelVolumeRampIsPerFrame(t *testing.T) {
	const (
		channelCount = 6
		frameCount   = 64
	)
	values := make([]float32, channelCount)
	for ch := range channelCount {
		values[ch] = float32(ch+1) / 8
	}

	m := mux.New(48000, channelCount, mux.FormatFloat32LE)
	src := float32LEFrames(frameCount, values)
	p := newPlayer(t, m, bytes.NewReader(src))
	p.Play()
	waitForBufferedSize(t, p, len(src))
	p.SetVolume(0.5)

	buf := make([]float32, frameCount*channelCount)
	m.ReadFloat32s(buf)
	for f := range frameCount {
		rate := float64(f) / frameCount
		want := 0.5*rate + (1 - rate)
		for ch := range channelCount {
			got := float64(buf[f*channelCount+ch] / values[ch])
			if math.Abs(got-want) > 1e-6 {
				t.Fatalf("frame %d, channel %d: volume %v; want %v", f, ch, got, want)
			}
		}
	}
}

// A buffer size that is not a multiple of the frame size leaves a partial frame
// after a mixer read. The next read must still start at the first channel.
func TestRefillKeepsFrameBoundaries(t *testing.T) {
	const (
		channelCount = 6
		frameCount   = 4
	)
	var src []byte
	for range frameCount {
		for ch := range channelCount {
			src = append(src, byte(128+16*(ch+1)))
		}
	}

	m := mux.New(48000, channelCount, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, bytes.NewReader(src))
	p.SetBufferSize(8)
	p.Play()

	buf := make([]float32, 2*channelCount)
	for frame := range frameCount {
		waitForBufferedSize(t, p, channelCount)
		m.ReadFloat32s(buf)
		for i, got := range buf {
			var want float32
			if i < channelCount {
				want = float32(16*(i+1)) / 128
			}
			if got != want {
				t.Fatalf("read %d, sample %d: got %v; want %v", frame, i, got, want)
			}
		}
	}
}

func TestBufferSizeSmallerThanFrameStillPlays(t *testing.T) {
	const channelCount = 6
	m := mux.New(48000, channelCount, mux.FormatUnsignedInt8)
	p := newPlayer(t, m, &constReader{value: 192})
	p.SetBufferSize(1)
	p.Play()
	waitForBufferedSize(t, p, channelCount)

	buf := make([]float32, channelCount)
	m.ReadFloat32s(buf)
	for i, got := range buf {
		if got != 0.5 {
			t.Errorf("sample %d: got %v; want 0.5", i, got)
		}
	}
}
