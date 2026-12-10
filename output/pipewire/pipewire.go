//go:build linux

// Package pipewire outputs PCM straight into the PipeWire session bus.
//
// The binding is github.com/bnema/purego-pipewire: pure Go over purego, so no
// CGO and no libpulse. Liino deliberately does not use the ALSA path here -
// Quaver runs inside desktop sessions where PipeWire or its PulseAudio
// compatibility layer owns the sound card, and opening /dev/snd directly would
// either fail with EBUSY or steal the device from the session.
package pipewire

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	pw "github.com/bnema/purego-pipewire/pipewire"

	"github.com/team-quaver/liino/output"
	"github.com/team-quaver/liino/pcm"
)

// DefaultID is the only endpoint this driver can address today: whatever
// node PipeWire's session manager picks as the default sink.
const DefaultID = "pipewire/default"

type driver struct{}

func (driver) Name() string  { return "pipewire" }
func (driver) Priority() int { return 0 }

var (
	rtOnce sync.Once
	rt     pw.Runtime
	rtErr  error
)

// runtime initialises the PipeWire library once per process.
func runtime() (pw.Runtime, error) {
	rtOnce.Do(func() {
		rt, rtErr = pw.Init()
	})
	if rtErr != nil {
		return nil, fmt.Errorf("%w: %v", output.ErrUnavailable, rtErr)
	}
	return rt, nil
}

func (driver) Probe() (bool, string) {
	if _, err := runtime(); err != nil {
		return false, err.Error()
	}
	return true, "PipeWire session bus"
}

// Devices reports the session default sink. Selecting an individual PipeWire
// node needs stream "node.target" plumbing that upstream's Player does not
// expose yet; see the driver notes in README.md.
func (driver) Devices() ([]output.Device, error) {
	if _, err := runtime(); err != nil {
		return nil, err
	}
	return []output.Device{{
		ID:      DefaultID,
		Driver:  "pipewire",
		Name:    "PipeWire default sink",
		Default: true,
		Native:  "session manager selection",
		Formats: []pcm.Format{pcm.DefaultFormat()},
	}}, nil
}

func (driver) Open(opts output.Options) (output.Output, error) {
	if _, err := runtime(); err != nil {
		return nil, err
	}
	if opts.DeviceID != "" && opts.DeviceID != DefaultID {
		return nil, fmt.Errorf("%w: %s (PipeWire targets the session default sink)",
			output.ErrNoSuchDevice, opts.DeviceID)
	}

	s := &session{
		format: opts.Format,
		period: opts.PeriodFrames,
		device: output.Device{ID: DefaultID, Driver: "pipewire", Name: "PipeWire default sink", Default: true},
	}
	s.pump = output.NewPump(opts.Source, opts.Format, opts.OnUnderrun, opts.OnError, opts.Log)

	positions := spaPositions(opts.Layout, opts.Format.Channels)
	player, err := pw.NewPlayer(pw.PlayerConfig{
		SampleRate:      opts.Format.SampleRate,
		Channels:        opts.Format.Channels,
		FramesPerBuffer: opts.PeriodFrames,
		SampleFormat:    pw.SampleFormatF32,
		UnderrunPolicy:  pw.UnderrunFillSilence,
		// The OS mixer reads these; without them the client is named after the
		// host binary (Electron shows up as "electron").
		AppName:      opts.AppName,
		StreamName:   opts.StreamName,
		MediaRole:    "Music",
		AdaptiveRate: opts.AdaptiveRate,
		Positions:    positions,
	}, pw.PlayerCallbacks{
		Fill:       s.fill,
		OnUnderrun: func(frames int) { s.Logf("graph underrun, %d frames filled with silence", frames) },
		OnDrain:    func() { s.Logf("stream drained") },
		OnError:    func(err error) { s.ReportError(fmt.Errorf("pipewire: %w", err)) },
		OnStateChange: func(state pw.PlayerState) {
			s.Logf("player state %s", stateName(state))
		},
	})
	if err != nil {
		return nil, err
	}
	s.player = player
	s.Logf("stream created: %d Hz / %d ch / %d frames per buffer",
		opts.Format.SampleRate, opts.Format.Channels, opts.PeriodFrames)
	return s, nil
}

type session struct {
	player pw.Player
	pump   *output.Pump
	format pcm.Format
	period int
	device output.Device

	mu     sync.Mutex
	state  output.State
	paused atomic.Bool
	// running mirrors state == output.StateRunning for the loop-thread
	// callback. The callback must never take mu: Start/Stop hold it while the
	// graph is (re)scheduled, and blocking that thread is an audible gap at
	// best, a lock-order inversion at worst.
	running atomic.Bool
}

// fill runs on the PipeWire loop thread: copy frames into the planar graph
// buffers, never block, never allocate.
func (s *session) fill(buf *pw.PCMBuffer) (int, error) {
	if buf == nil || buf.Frames <= 0 {
		return 0, nil
	}
	if s.paused.Load() || !s.running.Load() {
		for _, row := range buf.Samples {
			clear(row)
		}
		return buf.Frames, nil
	}
	return s.pump.FillPlanar(buf.Samples, buf.Frames, buf.Stride), nil
}

func (s *session) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == output.StateClosed {
		return output.ErrClosed
	}
	if s.state == output.StateRunning {
		return nil
	}
	s.paused.Store(false)
	s.running.Store(true)
	if err := s.player.Start(); err != nil {
		s.running.Store(false)
		return err
	}
	s.state = output.StateRunning
	return nil
}

// Pause keeps the stream active and feeds silence: the graph stays scheduled,
// so there is no click or renegotiation on resume.
func (s *session) Pause() error {
	if s.State() == output.StateClosed {
		return output.ErrClosed
	}
	s.paused.Store(true)
	return nil
}

func (s *session) Resume() error {
	if s.State() != output.StateRunning {
		return s.Start()
	}
	s.paused.Store(false)
	return nil
}

func (s *session) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopLocked()
}

func (s *session) stopLocked() error {
	if s.state == output.StateClosed {
		return output.ErrClosed
	}
	s.paused.Store(true)
	s.running.Store(false)
	if s.state == output.StateRunning {
		if err := s.player.Stop(); err != nil {
			return err
		}
	}
	s.state = output.StateStopped
	return nil
}

func (s *session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == output.StateClosed {
		return nil
	}
	s.running.Store(false)
	err := s.player.Close()
	s.state = output.StateClosed
	return err
}

func (s *session) State() output.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *session) Device() output.Device { return s.device }
func (s *session) Format() pcm.Format    { return s.format }

func (s *session) FramesWritten() uint64 { w, _ := s.pump.Counters(); return w }
func (s *session) Underruns() uint64     { _, u := s.pump.Counters(); return u }

func (s *session) Latency() time.Duration {
	return time.Duration(s.period) * time.Second / time.Duration(s.format.SampleRate)
}

func (s *session) Reset() { s.pump.Reset() }

func (s *session) ReportError(err error) {
	if err != nil && !errors.Is(err, output.ErrClosed) {
		s.pump.ReportError(err)
	}
}

func (s *session) Logf(format string, args ...any) { s.pump.Logf("[pipewire] "+format, args...) }

func stateName(st pw.PlayerState) string {
	switch st {
	case pw.PlayerStateIdle:
		return "idle"
	case pw.PlayerStateStarting:
		return "starting"
	case pw.PlayerStatePlaying:
		return "playing"
	case pw.PlayerStatePaused:
		return "paused"
	case pw.PlayerStateStopped:
		return "stopped"
	case pw.PlayerStateClosing:
		return "closing"
	case pw.PlayerStateClosed:
		return "closed"
	case pw.PlayerStateError:
		return "error"
	default:
		return fmt.Sprintf("state(%d)", int(st))
	}
}

func init() { output.Register(driver{}) }

// spaPositions maps a pcm.Layout onto PipeWire's channel map (enum
// spa_audio_channel), one position per channel in data order. It returns nil
// when the layout does not describe exactly these channels: an unpositioned
// stream makes PipeWire's channelmixer keep only the front pair and drop the
// rest, so the caller must fold to stereo instead of handing over what it
// cannot describe.
func spaPositions(layout pcm.Layout, channels int) []uint32 {
	if channels <= 0 || len(layout) != channels || !layout.Known() {
		return nil
	}
	out := make([]uint32, 0, len(layout))
	for _, p := range layout {
		id, ok := spaPosition(p)
		if !ok {
			return nil
		}
		out = append(out, id)
	}
	return out
}

// spaPosition maps one pcm.Position onto enum spa_audio_channel.
func spaPosition(p pcm.Position) (uint32, bool) {
	switch p {
	case pcm.PositionUnknown:
		return 0, true // SPA_AUDIO_CHANNEL_UNKNOWN
	case pcm.PositionNA:
		return 1, true
	case pcm.PositionMono:
		return 2, true
	case pcm.PositionFrontLeft:
		return 3, true
	case pcm.PositionFrontRight:
		return 4, true
	case pcm.PositionFrontCenter:
		return 5, true
	case pcm.PositionLowFrequency:
		return 6, true
	case pcm.PositionSideLeft:
		return 7, true
	case pcm.PositionSideRight:
		return 8, true
	case pcm.PositionFrontLeftOfCenter:
		return 9, true
	case pcm.PositionFrontRightOfCenter:
		return 10, true
	case pcm.PositionRearCenter:
		return 11, true
	case pcm.PositionRearLeft:
		return 12, true
	case pcm.PositionRearRight:
		return 13, true
	case pcm.PositionTopCenter:
		return 14, true
	case pcm.PositionTopFrontLeft:
		return 15, true
	case pcm.PositionTopFrontCenter:
		return 16, true
	case pcm.PositionTopFrontRight:
		return 17, true
	case pcm.PositionTopRearLeft:
		return 18, true
	case pcm.PositionTopRearCenter:
		return 19, true
	case pcm.PositionTopRearRight:
		return 20, true
	}
	return 0, false
}
