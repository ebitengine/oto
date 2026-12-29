// Copyright 2019 The Oto Authors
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

package main

import (
	"flag"
	"fmt"
	"io"
	"math"
	"runtime"
	"sync"
	"time"

	"github.com/ebitengine/oto/v3"
)

var (
	sampleRate   = flag.Int("samplerate", 48000, "sample rate")
	channelCount = flag.Int("channelcount", 2, "number of channels")
	format       = flag.String("format", "s16le", "source format (u8, s16le, or f32le)")
	speakerTest  = flag.Bool("speakertest", false, "play a tone on each channel in turn and print the speaker's name")
)

var speakerNames = [][]string{
	1: {"front center"},
	2: {"front left", "front right"},
	3: {"front left", "front right", "front center"},
	4: {"front left", "front right", "back left", "back right"},
	5: {"front left", "front right", "front center", "side left", "side right"},
	6: {"front left", "front right", "front center", "low frequency", "side left", "side right"},
	7: {"front left", "front right", "front center", "low frequency", "back center", "side left", "side right"},
	8: {"front left", "front right", "front center", "low frequency", "back left", "back right", "side left", "side right"},
}

type SineWave struct {
	freq   float64
	length int64
	pos    int64

	channelCount int
	channel      int // -1 for all channels
	format       oto.Format

	remaining []byte
}

func formatByteLength(format oto.Format) int {
	switch format {
	case oto.FormatFloat32LE:
		return 4
	case oto.FormatUnsignedInt8:
		return 1
	case oto.FormatSignedInt16LE:
		return 2
	default:
		panic(fmt.Sprintf("unexpected format: %d", format))
	}
}

func NewSineWave(freq float64, duration time.Duration, channelCount int, format oto.Format) *SineWave {
	l := int64(channelCount) * int64(formatByteLength(format)) * int64(*sampleRate) * int64(duration) / int64(time.Second)
	l = l / 4 * 4
	return &SineWave{
		freq:         freq,
		length:       l,
		channelCount: channelCount,
		channel:      -1,
		format:       format,
	}
}

func (s *SineWave) Read(buf []byte) (int, error) {
	if len(s.remaining) > 0 {
		n := copy(buf, s.remaining)
		copy(s.remaining, s.remaining[n:])
		s.remaining = s.remaining[:len(s.remaining)-n]
		return n, nil
	}

	if s.pos == s.length {
		return 0, io.EOF
	}

	eof := false
	if s.pos+int64(len(buf)) > s.length {
		buf = buf[:s.length-s.pos]
		eof = true
	}

	var origBuf []byte
	if len(buf)%4 > 0 {
		origBuf = buf
		buf = make([]byte, len(origBuf)+4-len(origBuf)%4)
	}

	length := float64(*sampleRate) / float64(s.freq)

	num := formatByteLength(s.format) * s.channelCount
	p := s.pos / int64(num)
	switch s.format {
	case oto.FormatFloat32LE:
		for i := 0; i < len(buf)/num; i++ {
			v := math.Sin(2*math.Pi*float64(p)/length) * 0.3
			for ch := 0; ch < s.channelCount; ch++ {
				bs := math.Float32bits(float32(s.gain(ch) * v))
				buf[num*i+4*ch] = byte(bs)
				buf[num*i+1+4*ch] = byte(bs >> 8)
				buf[num*i+2+4*ch] = byte(bs >> 16)
				buf[num*i+3+4*ch] = byte(bs >> 24)
			}
			p++
		}
	case oto.FormatUnsignedInt8:
		for i := 0; i < len(buf)/num; i++ {
			const max = 127
			v := math.Sin(2*math.Pi*float64(p)/length) * 0.3 * max
			for ch := 0; ch < s.channelCount; ch++ {
				b := int(s.gain(ch) * v)
				buf[num*i+ch] = byte(b + 128)
			}
			p++
		}
	case oto.FormatSignedInt16LE:
		for i := 0; i < len(buf)/num; i++ {
			const max = 32767
			v := math.Sin(2*math.Pi*float64(p)/length) * 0.3 * max
			for ch := 0; ch < s.channelCount; ch++ {
				b := int16(s.gain(ch) * v)
				buf[num*i+2*ch] = byte(b)
				buf[num*i+1+2*ch] = byte(b >> 8)
			}
			p++
		}
	}

	s.pos += int64(len(buf))

	n := len(buf)
	if origBuf != nil {
		n = copy(origBuf, buf)
		s.remaining = buf[n:]
	}

	if eof {
		return n, io.EOF
	}
	return n, nil
}

func (s *SineWave) gain(ch int) float64 {
	if s.channel < 0 || s.channel == ch {
		return 1
	}
	return 0
}

func play(context *oto.Context, freq float64, duration time.Duration, channelCount int, format oto.Format) *oto.Player {
	p := context.NewPlayer(NewSineWave(freq, duration, channelCount, format))
	p.Play()
	return p
}

func run() error {
	const (
		freqC = 523.3
		freqE = 659.3
		freqG = 784.0
	)

	op := &oto.NewContextOptions{}
	op.SampleRate = *sampleRate
	op.ChannelCount = *channelCount

	switch *format {
	case "f32le":
		op.Format = oto.FormatFloat32LE
	case "u8":
		op.Format = oto.FormatUnsignedInt8
	case "s16le":
		op.Format = oto.FormatSignedInt16LE
	default:
		return fmt.Errorf("format must be u8, s16le, or f32le but: %s", *format)
	}
	c, ready, err := oto.NewContext(op)
	if err != nil {
		return err
	}
	<-ready
	if err := c.Err(); err != nil {
		return err
	}

	if *speakerTest {
		return runSpeakerTest(c, op.ChannelCount, op.Format)
	}

	var wg sync.WaitGroup
	var players []*oto.Player
	var m sync.Mutex

	wg.Go(func() {
		p := play(c, freqC, 3*time.Second, op.ChannelCount, op.Format)
		m.Lock()
		players = append(players, p)
		m.Unlock()
		time.Sleep(3 * time.Second)
	})

	wg.Go(func() {
		time.Sleep(1 * time.Second)
		p := play(c, freqE, 3*time.Second, op.ChannelCount, op.Format)
		m.Lock()
		players = append(players, p)
		m.Unlock()
		time.Sleep(3 * time.Second)
	})

	wg.Go(func() {
		time.Sleep(2 * time.Second)
		p := play(c, freqG, 3*time.Second, op.ChannelCount, op.Format)
		m.Lock()
		players = append(players, p)
		m.Unlock()
		time.Sleep(3 * time.Second)
	})

	wg.Wait()

	// Keep the players alive so that they are not garbage-collected.
	runtime.KeepAlive(players)

	return nil
}

func runSpeakerTest(c *oto.Context, channelCount int, format oto.Format) error {
	n, err := oto.DefaultDeviceChannelCount()
	fmt.Printf("default device channel count: %d (error: %v)\n", n, err)

	for ch := range channelCount {
		fmt.Printf("channel %d: %s\n", ch+1, speakerNames[channelCount][ch])
		s := NewSineWave(440, time.Second, channelCount, format)
		s.channel = ch
		p := c.NewPlayer(s)
		p.Play()
		for p.IsPlaying() {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil
}

func main() {
	flag.Parse()
	if err := run(); err != nil {
		panic(err)
	}
}
