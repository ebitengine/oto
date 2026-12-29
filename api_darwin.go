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
	"fmt"
	"structs"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	avAudioSessionErrorCodeCannotStartPlaying    = 0x21706c61 // '!pla'
	avAudioSessionErrorCodeCannotInterruptOthers = 0x21696e74 // '!int'
	avAudioSessionErrorCodeSiriIsRecording       = 0x73697269 // 'siri'
	avAudioSessionErrorCodeUnspecified           = 0x77686174 // 'what'
)

const (
	kAudioQueueErr_QueueInvalidated = 0xfffefb91
)

const (
	// kAudioHardwareIllegalOperationError is returned by AudioQueueStart when the
	// operation is not possible at the moment, e.g. while media services are
	// restarting (#242).
	kAudioHardwareIllegalOperationError = 0x6e6f7065 // 'nope'
)

const (
	kAudioFormatLinearPCM = 0x6C70636D // 'lpcm'
)

const (
	kAudioFormatFlagIsFloat = 1 << 0 // 0x1
)

type _AudioStreamBasicDescription struct {
	mSampleRate       float64
	mFormatID         uint32
	mFormatFlags      uint32
	mBytesPerPacket   uint32
	mFramesPerPacket  uint32
	mBytesPerFrame    uint32
	mChannelsPerFrame uint32
	mBitsPerChannel   uint32
	mReserved         uint32
}

const (
	kAudioQueueProperty_ChannelLayout = 0x6171636c // 'aqcl'

	kAudioChannelLayoutTag_UseChannelDescriptions = 0

	kAudioChannelLabel_Left              = 1
	kAudioChannelLabel_Right             = 2
	kAudioChannelLabel_Center            = 3
	kAudioChannelLabel_LFEScreen         = 4
	kAudioChannelLabel_LeftSurround      = 5
	kAudioChannelLabel_RightSurround     = 6
	kAudioChannelLabel_CenterSurround    = 9
	kAudioChannelLabel_RearSurroundLeft  = 33
	kAudioChannelLabel_RearSurroundRight = 34
)

// channelLabels is the CoreAudio label of each channel, indexed by the channel count.
// The surround labels follow CoreAudio's own layouts: the side speakers are LeftSurround and RightSurround,
// and the back speakers of 7.1 are RearSurroundLeft and RearSurroundRight.
var channelLabels = [...][]uint32{
	3: {kAudioChannelLabel_Left, kAudioChannelLabel_Right, kAudioChannelLabel_Center},
	4: {kAudioChannelLabel_Left, kAudioChannelLabel_Right, kAudioChannelLabel_LeftSurround, kAudioChannelLabel_RightSurround},
	5: {kAudioChannelLabel_Left, kAudioChannelLabel_Right, kAudioChannelLabel_Center, kAudioChannelLabel_LeftSurround, kAudioChannelLabel_RightSurround},
	6: {kAudioChannelLabel_Left, kAudioChannelLabel_Right, kAudioChannelLabel_Center, kAudioChannelLabel_LFEScreen, kAudioChannelLabel_LeftSurround, kAudioChannelLabel_RightSurround},
	7: {kAudioChannelLabel_Left, kAudioChannelLabel_Right, kAudioChannelLabel_Center, kAudioChannelLabel_LFEScreen, kAudioChannelLabel_CenterSurround, kAudioChannelLabel_LeftSurround, kAudioChannelLabel_RightSurround},
	8: {kAudioChannelLabel_Left, kAudioChannelLabel_Right, kAudioChannelLabel_Center, kAudioChannelLabel_LFEScreen, kAudioChannelLabel_RearSurroundLeft, kAudioChannelLabel_RearSurroundRight, kAudioChannelLabel_LeftSurround, kAudioChannelLabel_RightSurround},
}

type _AudioChannelDescription struct {
	_             structs.HostLayout
	mChannelLabel uint32
	mChannelFlags uint32
	mCoordinates  [3]float32
}

// _AudioChannelLayout has a fixed-size array in place of the C struct's variable-length one.
type _AudioChannelLayout struct {
	_                          structs.HostLayout
	mChannelLayoutTag          uint32
	mChannelBitmap             uint32
	mNumberChannelDescriptions uint32
	mChannelDescriptions       [8]_AudioChannelDescription
}

const (
	kAudioTimeStampSampleTimeValid = 1 << 0
	kAudioTimeStampHostTimeValid   = 1 << 1
)

type _AudioQueueRef uintptr

type _SMPTETime struct {
	_                structs.HostLayout
	mSubframes       int16
	mSubframeDivisor int16
	mCounter         uint32
	mType            uint32
	mFlags           uint32
	mHours           int16
	mMinutes         int16
	mSeconds         int16
	mFrames          int16
}

type _AudioTimeStamp struct {
	_              structs.HostLayout
	mSampleTime    float64
	mHostTime      uint64
	mRateScalar    float64
	mWordClockTime uint64
	mSMPTETime     _SMPTETime
	mFlags         uint32
	mReserved      uint32
}

type _mach_timebase_info_data_t struct {
	_     structs.HostLayout
	numer uint32
	denom uint32
}

type _AudioStreamPacketDescription struct {
	mStartOffset            int64
	mVariableFramesInPacket uint32
	mDataByteSize           uint32
}

type _AudioQueueBufferRef *_AudioQueueBuffer

type _AudioQueueBuffer struct {
	mAudioDataBytesCapacity uint32
	mAudioData              uintptr // void*
	mAudioDataByteSize      uint32
	mUserData               uintptr // void*

	mPacketDescriptionCapacity uint32
	mPacketDescriptions        *_AudioStreamPacketDescription
	mPacketDescriptionCount    uint32
}

type _AudioQueueOutputCallback func(inUserData unsafe.Pointer, inAQ _AudioQueueRef, inBuffer _AudioQueueBufferRef)

func initializeAPI() error {
	toolbox, err := purego.Dlopen("/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return err
	}
	purego.RegisterLibFunc(&_AudioQueueNewOutput, toolbox, "AudioQueueNewOutput")
	purego.RegisterLibFunc(&_AudioQueueAllocateBuffer, toolbox, "AudioQueueAllocateBuffer")
	purego.RegisterLibFunc(&_AudioQueueEnqueueBuffer, toolbox, "AudioQueueEnqueueBuffer")
	purego.RegisterLibFunc(&_AudioQueueStart, toolbox, "AudioQueueStart")
	purego.RegisterLibFunc(&_AudioQueuePause, toolbox, "AudioQueuePause")
	purego.RegisterLibFunc(&_AudioQueueDispose, toolbox, "AudioQueueDispose")
	purego.RegisterLibFunc(&_AudioQueueGetCurrentTime, toolbox, "AudioQueueGetCurrentTime")
	purego.RegisterLibFunc(&_AudioQueueSetProperty, toolbox, "AudioQueueSetProperty")

	system, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return err
	}
	purego.RegisterLibFunc(&_mach_absolute_time, system, "mach_absolute_time")
	purego.RegisterLibFunc(&_mach_timebase_info, system, "mach_timebase_info")
	if kr := _mach_timebase_info(&theTimebase); kr != 0 {
		return fmt.Errorf("oto: mach_timebase_info failed: %d", kr)
	}

	initializeSessionAPI()
	if err := initializeDeviceAPI(); err != nil {
		return err
	}

	return nil
}

// theTimebase is the ratio of nanoseconds to the ticks of the host time.
var theTimebase _mach_timebase_info_data_t

// hostTimeToTime converts a host time, in the ticks mach_absolute_time counts, to a time.Time.
func hostTimeToTime(hostTime uint64) time.Time {
	now := time.Now()
	ticks := int64(hostTime - _mach_absolute_time())
	return now.Add(time.Duration(ticks * int64(theTimebase.numer) / int64(theTimebase.denom)))
}

var _AudioQueueNewOutput func(inFormat *_AudioStreamBasicDescription, inCallbackProc _AudioQueueOutputCallback, inUserData unsafe.Pointer, inCallbackRunLoop uintptr, inCallbackRunLoopMod uintptr, inFlags uint32, outAQ *_AudioQueueRef) uintptr

var _AudioQueueAllocateBuffer func(inAQ _AudioQueueRef, inBufferByteSize uint32, outBuffer *_AudioQueueBufferRef) uintptr

var _AudioQueueEnqueueBuffer func(inAQ _AudioQueueRef, inBuffer _AudioQueueBufferRef, inNumPacketDescs uint32, inPackets []_AudioStreamPacketDescription) uintptr

var _AudioQueueStart func(inAQ _AudioQueueRef, inStartTime *_AudioTimeStamp) uintptr

var _AudioQueuePause func(inAQ _AudioQueueRef) uintptr

var _AudioQueueDispose func(inAQ _AudioQueueRef, inImmediate bool) uintptr

var _AudioQueueGetCurrentTime func(inAQ _AudioQueueRef, inTimeline uintptr, outTimeStamp *_AudioTimeStamp, outTimelineDiscontinuity uintptr) uintptr

var _AudioQueueSetProperty func(inAQ _AudioQueueRef, inID uint32, inData unsafe.Pointer, inDataSize uint32) uintptr

var _mach_absolute_time func() uint64

var _mach_timebase_info func(info *_mach_timebase_info_data_t) int32
