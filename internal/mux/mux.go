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

// Package mux offers APIs for a low-level multiplexer of audio players.
// Usually you don't have to use this package directly.
package mux

import (
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Format must be kept in sync with oto's Format.
type Format int

const (
	FormatFloat32LE Format = iota
	FormatUnsignedInt8
	FormatSignedInt16LE
)

func (f Format) ByteLength() int {
	switch f {
	case FormatFloat32LE:
		return 4
	case FormatUnsignedInt8:
		return 1
	case FormatSignedInt16LE:
		return 2
	}
	panic(fmt.Sprintf("mux: unexpected format: %d", f))
}

// Mux is a low-level multiplexer of audio players.
type Mux struct {
	sampleRate   int
	channelCount int
	format       Format

	// playersMu must not be held while locking a player.
	playersMu sync.Mutex
	players   map[*playerImpl]struct{}
	cond      *sync.Cond

	// stopped says Stop was called, and the loop filling the players' buffers
	// returns. It is guarded by cond.L.
	stopped bool

	// mixed counts the samples ReadFloat32s and ReadSilence have output.
	mixed atomic.Int64

	// playedMu guards the driver's last report: frame playedFrame of the mix is
	// played at playedAt, reported at reportedAt, while playedKnown is set.
	playedMu    sync.Mutex
	playedKnown bool
	playedFrame int64
	playedAt    time.Time
	reportedAt  time.Time
}

// maxSentSpans is the most spans of the mix a player remembers its data went
// into while they may be unplayed.
const maxSentSpans = 256

// reportLifetime is how long a report of when a frame is played holds.
const reportLifetime = time.Second

// maxReportedDelay is the furthest after a report that the frame it reports
// can be played.
const maxReportedDelay = 2 * time.Second

// New creates a new Mux.
func New(sampleRate int, channelCount int, format Format) *Mux {
	m := &Mux{
		sampleRate:   sampleRate,
		channelCount: channelCount,
		format:       format,
		cond:         sync.NewCond(&sync.Mutex{}),
	}
	go m.loop()
	return m
}

func (m *Mux) shouldWait(players []*playerImpl) bool {
	for _, p := range players {
		if p.canReadSourceToBuffer() {
			return false
		}
	}
	return true
}

// wait waits until a player can read from its source, and returns the players.
// It reports false once the mux is stopped.
func (m *Mux) wait(players []*playerImpl) ([]*playerImpl, bool) {
	m.cond.L.Lock()
	defer m.cond.L.Unlock()

	for {
		if m.stopped {
			return players, false
		}
		clear(players)
		players = m.appendPlayers(players[:0])
		if !m.shouldWait(players) {
			return players, true
		}
		m.cond.Wait()
	}
}

func (m *Mux) loop() {
	var players []*playerImpl
	for {
		var ok bool
		players, ok = m.wait(players)
		if !ok {
			return
		}

		allZero := true
		for _, p := range players {
			n := p.readSourceToBuffer()
			if n != 0 {
				allZero = false
			}
		}

		// Sleeping is necessary especially on browsers.
		// Sometimes a player continues to read 0 bytes from the source and this loop can be a busy loop in such a case.
		if allZero {
			time.Sleep(time.Millisecond)
		}
	}
}

func (m *Mux) appendPlayers(players []*playerImpl) []*playerImpl {
	m.playersMu.Lock()
	defer m.playersMu.Unlock()

	for p := range m.players {
		players = append(players, p)
	}
	return players
}

func (m *Mux) addPlayer(player *playerImpl) {
	m.playersMu.Lock()
	defer m.playersMu.Unlock()

	if m.players == nil {
		m.players = map[*playerImpl]struct{}{}
	}
	m.players[player] = struct{}{}
}

func (m *Mux) removePlayer(player *playerImpl) {
	m.playersMu.Lock()
	defer m.playersMu.Unlock()

	delete(m.players, player)
}

// SetPlayed reports that frame of the mix is played at time at, where frame 0 is
// the first frame ReadFloat32s or ReadSilence output. A driver that reports calls
// SetPlayed at least once every reportLifetime while playing. A report holds for
// reportLifetime, and one with at more than maxReportedDelay after the report,
// or more than reportLifetime before it, is taken as unknown.
func (m *Mux) SetPlayed(frame int64, at time.Time) {
	now := time.Now()

	m.playedMu.Lock()
	defer m.playedMu.Unlock()

	if at.Sub(now) > maxReportedDelay || now.Sub(at) > reportLifetime {
		m.playedKnown = false
		return
	}
	m.playedKnown = true
	m.playedFrame = frame
	m.playedAt = at
	m.reportedAt = now
}

// ClearPlayed clears the driver's last report.
func (m *Mux) ClearPlayed() {
	m.playedMu.Lock()
	defer m.playedMu.Unlock()

	m.playedKnown = false
}

// played returns how many of the samples mixed have been played, and whether the
// driver reports it.
func (m *Mux) played() (int64, bool) {
	now := time.Now()

	m.playedMu.Lock()
	known, frame, at, reportedAt := m.playedKnown, m.playedFrame, m.playedAt, m.reportedAt
	m.playedMu.Unlock()

	if !known || now.Sub(reportedAt) > reportLifetime {
		return 0, false
	}
	// The frames around the one reported are played at the sample rate.
	frame += int64(now.Sub(at)) * int64(m.sampleRate) / int64(time.Second)
	// No more than is mixed has been played, as when the device has run dry
	// since the report.
	return min(frame*int64(m.channelCount), m.mixed.Load()), true
}

// Stop stops the Mux from reading the players' sources.
func (m *Mux) Stop() {
	m.cond.L.Lock()
	defer m.cond.L.Unlock()

	m.stopped = true
	m.cond.Broadcast()
}

func (m *Mux) signal() {
	// Callers must release player locks before signaling: wait inspects players
	// under the condition lock. Taking this lock also prevents a missed wakeup.
	m.cond.L.Lock()
	defer m.cond.L.Unlock()

	m.cond.Signal()
}

// ReadFloat32s fills buf with the multiplexed data of the players as float32 values.
func (m *Mux) ReadFloat32s(buf []float32) {
	players := m.appendPlayers(nil)

	for i := range buf {
		buf[i] = 0
	}
	start := m.mixed.Load()
	for _, p := range players {
		p.readBufferAndAdd(buf, start)
	}
	m.mixed.Add(int64(len(buf)))
	m.signal()
}

// ReadSilence fills buf with silence, which takes a place in the mix without
// consuming the players' data.
func (m *Mux) ReadSilence(buf []float32) {
	clear(buf)
	m.mixed.Add(int64(len(buf)))
}

type Player struct {
	p       *playerImpl
	cleanup runtime.Cleanup
}

type playerState int

const (
	// playerPaused is a paused state where the player keeps reading the source to fill its buffer.
	playerPaused playerState = iota

	// playerPausedAndStopReading is a paused state where the player must not read the source.
	// This state is entered by PauseAndStopReading, Reset, or Seek, and exited by Play.
	playerPausedAndStopReading

	// playerPlay is a state where the player is playing.
	playerPlay

	// playerClosed is a state where the player is closed and no longer usable.
	playerClosed
)

type playerImpl struct {
	mux        *Mux
	src        io.Reader
	prevVolume float64
	volume     float64
	state      playerState
	buf        []byte
	// readPos is the offset of the unconsumed data in buf.
	readPos    int
	eof        bool
	bufferSize int

	// err is the error reported by Err.
	// Once err is set, the player is closed.
	err error

	// srcErr is an error from the source that is not reported by err yet.
	// It is moved to err after the data read before it is mixed or discarded.
	srcErr error

	// reading reports whether a read from the source is in flight.
	reading bool

	// seeking suppresses source reads and mixing until the source Seek finishes,
	// including while waiting for an ongoing Read. Play/pause controls and other
	// seeks wait for it to finish.
	seeking bool

	// readCond is signaled when reading or seeking becomes false.
	readCond *sync.Cond

	// srcGen is a generation counter of the source position.
	// The result of a read that started at an older generation is stale and must be discarded.
	srcGen int

	// sent holds the spans of the mix this player's data went into, oldest
	// first, while they may be unplayed.
	sent []sentSpan

	m sync.Mutex
}

// A sentSpan is a span of the mix, from sample start to end, that a player's
// data went into, one sample of the data to each sample of the mix.
type sentSpan struct {
	start int64
	end   int64
}

func (m *Mux) NewPlayer(src io.Reader) *Player {
	p := &playerImpl{
		mux:        m,
		src:        src,
		prevVolume: 1,
		volume:     1,
		bufferSize: m.defaultBufferSize(),
	}
	p.readCond = sync.NewCond(&p.m)
	pl := &Player{
		p: p,
	}
	pl.cleanup = runtime.AddCleanup(pl, func(p *playerImpl) {
		_ = p.Close()
	}, pl.p)
	return pl
}

func (p *Player) Err() error {
	return p.p.Err()
}

func (p *playerImpl) Err() error {
	p.m.Lock()
	defer p.m.Unlock()

	return p.err
}

func (p *Player) Play() {
	p.p.Play()
}

func (p *playerImpl) Play() {
	defer p.mux.signal()

	p.m.Lock()
	defer p.m.Unlock()

	p.waitForSeekImpl()

	p.playImpl()
}

func (p *Player) SetBufferSize(bufferSize int) {
	p.p.setBufferSize(bufferSize)
}

func (p *playerImpl) setBufferSize(bufferSize int) {
	p.m.Lock()
	defer p.m.Unlock()

	p.bufferSize = bufferSize
	if bufferSize == 0 {
		p.bufferSize = p.mux.defaultBufferSize()
	}
}

var theBufPool = sync.Pool{
	New: func() any {
		var buf []byte
		return &buf
	},
}

func getBufferFromPool(size int) *[]byte {
	buf := theBufPool.Get().(*[]byte)

	if cap(*buf) < size {
		*buf = make([]byte, size)
	}

	*buf = (*buf)[:size]

	return buf
}

// playImpl starts playing without reading the source.
// The buffer is filled by the mux loop.
//
// When playImpl is called, the mutex m must be locked.
func (p *playerImpl) playImpl() {
	if p.err != nil {
		return
	}
	if p.state != playerPaused && p.state != playerPausedAndStopReading {
		return
	}
	if p.drained() {
		return
	}
	p.state = playerPlay

	p.mux.addPlayer(p)
}

func (p *Player) Pause() {
	p.p.Pause()
}

func (p *playerImpl) Pause() {
	p.m.Lock()
	defer p.m.Unlock()

	p.waitForSeekImpl()

	if p.state != playerPlay {
		return
	}
	p.state = playerPaused
}

func (p *Player) PauseAndStopReading() {
	p.p.PauseAndStopReading()
}

func (p *playerImpl) PauseAndStopReading() {
	p.m.Lock()
	defer p.m.Unlock()

	p.waitForSeekImpl()

	p.pauseAndStopReadingImpl()
}

// pauseAndStopReadingImpl pauses playing and waits until an ongoing read from the source finishes.
// The buffer is kept as it is.
//
// When pauseAndStopReadingImpl is called, the mutex m must be locked.
func (p *playerImpl) pauseAndStopReadingImpl() {
	if p.state == playerClosed {
		return
	}

	p.state = playerPausedAndStopReading
	p.mux.removePlayer(p)

	// Wait until an ongoing read from the source finishes.
	// The source must not be read after this returns (#288).
	p.waitForReadImpl()
}

// waitForReadImpl waits for an in-flight source Read to finish.
// When waitForReadImpl is called, the mutex m must be locked.
func (p *playerImpl) waitForReadImpl() {
	for p.reading {
		p.readCond.Wait()
	}
}

func (p *Player) Seek(offset int64, whence int) (int64, error) {
	return p.p.Seek(offset, whence)
}

// waitForSeekImpl preserves the ordering of player controls while Seek releases m.
// When waitForSeekImpl is called, the mutex m must be locked.
func (p *playerImpl) waitForSeekImpl() {
	for p.seeking {
		p.readCond.Wait()
	}
}

func (p *playerImpl) Seek(offset int64, whence int) (int64, error) {
	// Check if the source implements io.Seeker.
	s, ok := p.src.(io.Seeker)
	if !ok {
		return 0, errors.New("mux: the source must implement io.Seeker")
	}

	defer p.mux.signal()

	p.prepareSeek()
	defer p.finishSeek()

	// A source may block in Seek. Do not hold the player lock needed by the mixer.
	return s.Seek(offset, whence)
}

// prepareSeek discards buffered data and waits for an ongoing Read without
// changing a playing player's state.
func (p *playerImpl) prepareSeek() {
	p.m.Lock()
	defer p.m.Unlock()

	p.waitForSeekImpl()
	// Prevent new reads and other seeks, including while waiting for an ongoing read.
	p.seeking = true

	// Reset the internal buffer.
	// The result of an ongoing read, if any, is data at the old position and must be discarded.
	if p.state != playerClosed {
		p.buf = p.buf[:0]
		p.readPos = 0
		p.eof = false
		p.srcGen++
		// The data sent before is from the old position.
		p.sent = p.sent[:0]

		// A paused player stops reading the source after seeking. A playing player
		// keeps its state so queries and volume changes do not observe a pause.
		if p.state != playerPlay {
			p.state = playerPausedAndStopReading
			p.mux.removePlayer(p)
		}
		// Wait until an ongoing read from the source finishes.
		// Otherwise the source would be sought while it is being read.
		p.waitForReadImpl()

		// The buffered data is discarded, so a pending source error is reported now.
		p.reportSourceErrorIfDrainedImpl()
	}
}

func (p *playerImpl) finishSeek() {
	p.m.Lock()
	defer p.m.Unlock()

	p.seeking = false
	p.readCond.Broadcast()
}

func (p *Player) Reset() {
	p.p.Reset()
}

func (p *playerImpl) Reset() {
	p.m.Lock()
	defer p.m.Unlock()

	p.waitForSeekImpl()

	p.pauseAndStopReadingImpl()

	// Clear the buffer states after waiting, as a read that was in flight might have
	// added data to the buffer or reached the end of the source.
	p.buf = p.buf[:0]
	p.readPos = 0
	p.eof = false
	p.sent = p.sent[:0]

	// The buffered data is discarded, so a pending source error is reported now.
	p.reportSourceErrorIfDrainedImpl()
}

func (p *Player) IsPlaying() bool {
	return p.p.IsPlaying()
}

func (p *playerImpl) IsPlaying() bool {
	p.m.Lock()
	defer p.m.Unlock()
	return p.state == playerPlay
}

func (p *Player) Volume() float64 {
	return p.p.Volume()
}

func (p *playerImpl) Volume() float64 {
	p.m.Lock()
	defer p.m.Unlock()
	return p.volume
}

func (p *Player) SetVolume(volume float64) {
	p.p.SetVolume(volume)
}

func (p *playerImpl) SetVolume(volume float64) {
	// A volume out of the range of [0, math.MaxFloat32] is treated as 0.
	// !(volume > 0) is true for NaN as well as for negative values.
	// A too large volume is rejected as the mixing narrows the volume to float32,
	// where such a volume becomes +Inf, and +Inf times a 0 sample is NaN.
	if !(volume > 0) || volume > math.MaxFloat32 {
		volume = 0
	}

	p.m.Lock()
	defer p.m.Unlock()
	p.volume = volume
	if p.state != playerPlay {
		p.prevVolume = volume
	}
}

func (p *Player) BufferedSize() int {
	return p.p.BufferedSize()
}

func (p *playerImpl) BufferedSize() int {
	p.m.Lock()
	defer p.m.Unlock()
	return p.buffered()
}

func (p *Player) UnplayedSize() int {
	return p.p.UnplayedSize()
}

func (p *playerImpl) UnplayedSize() int {
	p.m.Lock()
	defer p.m.Unlock()

	n := p.buffered()
	played, ok := p.mux.played()
	if !ok {
		// What is sent stays, as it may be played once the driver reports again,
		// as after Resume.
		return n
	}
	p.dropPlayed(played)
	for _, s := range p.sent {
		n += int(s.end-max(s.start, played)) * p.mux.format.ByteLength()
	}
	return n
}

// dropPlayed drops the spans sent that end by sample played of the mix.
//
// When dropPlayed is called, the mutex m must be locked.
func (p *playerImpl) dropPlayed(played int64) {
	i := 0
	for i < len(p.sent) && p.sent[i].end <= played {
		i++
	}
	p.sent = append(p.sent[:0], p.sent[i:]...)
}

// recordSent records that the player's data went into samples start to end of
// the mix.
//
// When recordSent is called, the mutex m must be locked.
func (p *playerImpl) recordSent(start, end int64) {
	// A span that follows on from the last merges with it, so a player that
	// plays on keeps one.
	if last := len(p.sent) - 1; last >= 0 && p.sent[last].end == start {
		p.sent[last].end = end
		return
	}
	if len(p.sent) == maxSentSpans {
		p.sent = append(p.sent[:0], p.sent[1:]...)
	}
	p.sent = append(p.sent, sentSpan{
		start: start,
		end:   end,
	})
}

func (p *Player) Close() error {
	p.cleanup.Stop()
	return p.p.Close()
}

func (p *playerImpl) Close() error {
	p.m.Lock()
	defer p.m.Unlock()

	p.waitForSeekImpl()
	return p.closeImpl()
}

func (p *playerImpl) closeImpl() error {
	p.mux.removePlayer(p)

	if p.state == playerClosed {
		return p.err
	}
	p.state = playerClosed
	p.returnBufferToPool()

	// A pending source error stays in srcErr, and Reset on this closed player would still move it to err.
	// This is left as it is: oto's Player.Close is deprecated and does nothing, so through oto a player is
	// closed only by setErrorImpl, which clears srcErr first, or by the cleanup once the player is unreachable.

	return p.err
}

func (p *playerImpl) buffered() int {
	return len(p.buf) - p.readPos
}

// drained reports whether the source has ended and the buffer has no whole sample left.
//
// When drained is called, the mutex m must be locked.
func (p *playerImpl) drained() bool {
	return p.eof && p.buffered() < p.mux.format.ByteLength()
}

// readBufferAndAdd adds the player's buffered data to buf, which goes into the
// mix from sample start.
func (p *playerImpl) readBufferAndAdd(buf []float32, start int64) int {
	p.m.Lock()
	defer p.m.Unlock()

	// Do not advance the volume ramp while seeking has discarded the buffer.
	if p.seeking || p.state != playerPlay {
		return 0
	}

	format := p.mux.format
	bitDepthInBytes := format.ByteLength()
	n := min(p.buffered()/bitDepthInBytes, len(buf))

	prevVolume := float32(p.prevVolume)
	volume := float32(p.volume)

	channelCount := p.mux.channelCount
	// The division must be done on floats, or a buffer with fewer samples than
	// channels makes rateDenom 0 and the ramp rate 0/0, i.e. NaN, silencing the
	// whole ramp.
	rateDenom := float32(n) / float32(channelCount)

	src := p.buf[p.readPos : p.readPos+n*bitDepthInBytes]

	for i := range n {
		var v float32
		switch format {
		case FormatFloat32LE:
			v = math.Float32frombits(uint32(src[4*i]) | uint32(src[4*i+1])<<8 | uint32(src[4*i+2])<<16 | uint32(src[4*i+3])<<24)
		case FormatUnsignedInt8:
			v8 := int(src[i])
			v = float32(v8-(1<<7)) / (1 << 7)
		case FormatSignedInt16LE:
			v16 := int16(src[2*i]) | (int16(src[2*i+1]) << 8)
			v = float32(v16) / (1 << 15)
		default:
			panic(fmt.Sprintf("mux: unexpected format: %d", format))
		}
		var s float32
		if volume == prevVolume {
			s = v * volume
		} else {
			rate := float32(i/channelCount) / rateDenom
			if rate > 1 {
				rate = 1
			}
			s = v * (volume*rate + prevVolume*(1-rate))
		}

		// Add the value only when the mixed value stays finite, and skip this player otherwise.
		// A float32 source can supply NaN or infinity, and the accumulation can overflow
		// with a large volume. As all the players are accumulated into one shared buffer,
		// a non-finite value there would destroy the other players' samples.
		// The comparisons are false for NaN and infinity.
		if mixed := buf[i] + s; -math.MaxFloat32 <= mixed && mixed <= math.MaxFloat32 {
			buf[i] = mixed
		}
	}

	p.prevVolume = p.volume

	if n > 0 {
		p.recordSent(start, start+int64(n))
	}

	// The consumed region is compacted lazily when the buffer is refilled.
	p.readPos += n * bitDepthInBytes
	if p.readPos == len(p.buf) {
		p.buf = p.buf[:0]
		p.readPos = 0
	}

	// A trailing partial sample can never be played and is dropped.
	if p.drained() {
		p.returnBufferToPool()
		p.state = playerPaused
		p.mux.removePlayer(p)
	}
	p.reportSourceErrorIfDrainedImpl()

	return n
}

func (p *playerImpl) canReadSourceToBuffer() bool {
	p.m.Lock()
	defer p.m.Unlock()

	if p.seeking || p.state == playerClosed || p.state == playerPausedAndStopReading {
		return false
	}
	if p.eof || p.srcErr != nil {
		return false
	}
	return p.buffered() < p.bufferSize
}

func (p *playerImpl) readSourceToBuffer() int {
	buf, gen := p.prepareSourceRead()
	if buf == nil {
		return 0
	}
	defer theBufPool.Put(buf)

	n, err := p.src.Read(*buf)
	return p.finishSourceRead(buf, gen, n, err)
}

func (p *playerImpl) prepareSourceRead() (*[]byte, int) {
	p.m.Lock()
	defer p.m.Unlock()

	if p.seeking || p.err != nil || p.srcErr != nil || p.state == playerClosed || p.state == playerPausedAndStopReading {
		return nil, 0
	}
	if p.buffered() >= p.bufferSize {
		return nil, 0
	}

	buf := getBufferFromPool(p.bufferSize - p.buffered())
	p.reading = true
	return buf, p.srcGen
}

func (p *playerImpl) finishSourceRead(buf *[]byte, gen, n int, err error) int {
	p.m.Lock()
	defer p.m.Unlock()

	p.reading = false
	p.readCond.Broadcast()

	// Close or Seek might be called while reading. In this case, discard the read result.
	if p.state == playerClosed || p.srcGen != gen {
		return 0
	}

	if p.buf == nil {
		p.buf = (*getBufferFromPool(p.bufferSize))[:0]
		p.readPos = 0
	}

	// Compact the unconsumed bytes to the front when the read result does not
	// fit at the tail of the backing array.
	buffered := p.buffered()
	if p.readPos > 0 && len(p.buf)+n > cap(p.buf) {
		copy(p.buf, p.buf[p.readPos:])
		p.buf = p.buf[:buffered]
		p.readPos = 0
	}

	p.buf = append(p.buf, (*buf)[:n]...)
	switch {
	case err == io.EOF:
		p.eof = true
		if p.drained() {
			p.returnBufferToPool()
			if p.state == playerPlay {
				p.state = playerPaused
			}
			p.mux.removePlayer(p)
		}
	case err != nil:
		// The data read before the error, including the data returned together with it, is mixed first.
		p.srcErr = err
		p.reportSourceErrorIfDrainedImpl()
	}
	return n
}

// reportSourceErrorIfDrainedImpl reports the pending source error if no whole sample is buffered.
//
// When reportSourceErrorIfDrainedImpl is called, the mutex m must be locked.
func (p *playerImpl) reportSourceErrorIfDrainedImpl() {
	if p.srcErr == nil {
		return
	}
	// A trailing partial sample is never played.
	if p.buffered() >= p.mux.format.ByteLength() {
		return
	}
	err := p.srcErr
	p.srcErr = nil
	p.setErrorImpl(err)
}

func (p *playerImpl) setErrorImpl(err error) {
	if p.err != nil {
		panic("mux: the player's error is already set")
	}
	p.err = err
	p.closeImpl()
}

func (p *playerImpl) returnBufferToPool() {
	if p.buf != nil {
		buf := p.buf
		theBufPool.Put(&buf)
		p.buf = nil
	}
	p.readPos = 0
}

// TODO: The term 'buffer' is confusing. Name each buffer with good terms.

// defaultBufferSize returns the default size of the buffer for the audio source.
// The mux loop reads the source into this buffer, and ReadFloat32s consumes it.
func (m *Mux) defaultBufferSize() int {
	bytesPerSample := m.channelCount * m.format.ByteLength()
	s := m.sampleRate * bytesPerSample / 2 // 0.5[s]
	// Align s in multiples of bytes per sample, or a buffer could have extra bytes.
	return s / bytesPerSample * bytesPerSample
}
