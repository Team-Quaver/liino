package liino

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/team-quaver/liino/decode"
	"github.com/team-quaver/liino/output"
	"github.com/team-quaver/liino/pcm"
)

// errOutputStale: the pipeline moved to another clock while opening output.
var errOutputStale = errors.New("liino: pipeline format changed while opening output")

// Read implements output.Source: the device callback drains the pipe and never
// takes the player lock, so a slow API call cannot starve the audio thread.
//
// The pipe carries the decoded source layout (5.1, 7.1, 7.1.4, ...). When the
// endpoint was opened for a different channel count — most commonly a stereo
// sink — this is where the fold happens, not in the decoder: swresample cannot
// rematrix layouts it does not know, and dropping channels there made 12-channel
// Opus ("臻品全景声 7.1") produce literally zero frames.
func (p *Player) Read(dst []float32) int {
	pipe := p.pipe.Load()
	inCh := pipe.Format().Channels
	outCh := int(p.outChannels.Load())
	if outCh <= 0 {
		outCh = pcm.DefaultChannels
	}
	if inCh == outCh {
		n := pipe.Read(dst)
		if n > 0 {
			p.outEQ.Process(dst[:n*outCh], outCh)
			p.outGain.Process(dst[:n*outCh], outCh)
			p.pulled.Add(uint64(n))
		}
		return n
	}
	frames := len(dst) / outCh
	if frames <= 0 {
		return 0
	}
	need := frames * inCh
	if cap(p.readBuf) < need {
		p.readBuf = make([]float32, need)
	}
	buf := p.readBuf[:need]
	n := pipe.Read(buf)
	if n <= 0 {
		return 0
	}
	pcm.MapChannels(dst[:n*outCh], buf[:n*inCh], n, inCh, outCh)
	p.outEQ.Process(dst[:n*outCh], outCh)
	p.outGain.Process(dst[:n*outCh], outCh)
	p.pulled.Add(uint64(n))
	return n
}

// Reset implements output.Source.
func (p *Player) Reset() { p.pulled.Store(0) }

// pipelineRate is the clock of the pipe the audio callback currently drains.
// Callers may hold p.mu; it only reads the atomic pipe pointer.
func (p *Player) pipelineRate() int {
	pipe := p.pipe.Load()
	if pipe == nil {
		return pcm.DefaultSampleRate
	}
	if rate := pipe.Format().SampleRate; rate > 0 {
		return rate
	}
	return pcm.DefaultSampleRate
}

// ringFrames keeps the ring's duration constant when the pipeline clock moves
// to the source rate: the configured depth is expressed at 48 kHz.
func (p *Player) ringFrames(rate int) int {
	if rate <= 0 || rate == pcm.DefaultSampleRate {
		return p.cfg.RingFrames
	}
	frames := p.cfg.RingFrames * rate / pcm.DefaultSampleRate
	if frames < pcm.ChunkFrames*4 {
		frames = pcm.ChunkFrames * 4
	}
	return frames
}

// prerollFrames is the buffered depth needed before the device starts, in the
// pipeline's current clock. The configured value is expressed at 48 kHz.
func (p *Player) prerollFrames() int {
	rate := p.pipelineRate()
	if rate <= 0 || rate == pcm.DefaultSampleRate {
		return p.cfg.PrerollFrames
	}
	return p.cfg.PrerollFrames * rate / pcm.DefaultSampleRate
}

// ensurePipe makes the pipe carry the given format. The callback may still be
// draining the old pipe; the pointer swap is atomic and the old pipe is
// interrupted so a producer blocked on it wakes up.
func (p *Player) ensurePipe(gen uint64, channels, rate int) {
	if channels <= 0 {
		channels = pcm.DefaultChannels
	}
	if rate <= 0 {
		rate = pcm.DefaultSampleRate
	}
	cur := p.pipe.Load()
	if cur != nil && cur.Format().Channels == channels && cur.Format().SampleRate == rate {
		return
	}
	next := pcm.NewPipe(p.ringFrames(rate), pcm.Format{SampleRate: rate, Channels: channels})
	next.Swap(gen)
	p.pipe.Store(next)
	if cur != nil {
		cur.Interrupt()
	}
}

// detachOutputForRate retires a session whose clock differs from the decoder's.
// The caller closes it before the pipe moves, so its callback never sees
// new-rate frames. retired=true means an old session was stopped and closed;
// oldRate is its clock. ok=false means a newer load superseded gen.
func (p *Player) detachOutputForRate(gen uint64, rate int) (oldRate int, retired, ok bool) {
	// Fast path: no session has to be retired (the common same-rate track
	// switch). Do not wait for an in-flight output open that holds outputMu;
	// a new load must be able to publish loaded and buffer while the previous
	// device open is still finishing.
	p.mu.Lock()
	if p.closed || p.gen.curLoad() != gen {
		p.mu.Unlock()
		return 0, false, false
	}
	if rate <= 0 {
		p.mu.Unlock()
		return 0, false, true
	}
	pipeRateChanged := false
	if pipe := p.pipe.Load(); pipe != nil && pipe.Format().SampleRate != rate {
		pipeRateChanged = true
	}
	if p.out == nil || p.out.Format().SampleRate == rate {
		if pipeRateChanged {
			p.gen.nextEpoch()
		}
		p.mu.Unlock()
		return 0, false, true
	}
	p.mu.Unlock()

	p.outputMu.Lock()
	defer p.outputMu.Unlock()
	p.mu.Lock()
	if p.closed || p.gen.curLoad() != gen {
		p.mu.Unlock()
		return 0, false, false
	}
	// Mark the format transition before the device session is retired: an
	// output open that captured the old clock must not commit between this
	// point and setStreamFormat.
	if pipe := p.pipe.Load(); pipe != nil && pipe.Format().SampleRate != rate {
		p.gen.nextEpoch()
	}
	if p.out == nil || p.out.Format().SampleRate == rate {
		p.mu.Unlock()
		return 0, false, true
	}
	out := p.out
	p.out = nil
	oldRate = out.Format().SampleRate
	p.mu.Unlock()
	_ = out.Stop()
	_ = out.Close()
	return oldRate, true, true
}

// setStreamFormat points pipe, DSP chain and clock at the decoder's format.
// A mismatched output must already be detached (see detachOutputForRate).
func (p *Player) setStreamFormat(gen uint64, channels, rate int) bool {
	if channels <= 0 {
		channels = pcm.DefaultChannels
	}
	if rate <= 0 {
		rate = pcm.DefaultSampleRate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.gen.curLoad() != gen {
		return false
	}
	pos := p.clock.position(p.pulled.Load())
	if pipe := p.pipe.Load(); pipe != nil && pipe.Format().SampleRate != rate {
		p.gen.nextEpoch()
	}
	p.ensurePipe(gen, channels, rate)
	p.chain.SetFormat(rate, channels)
	p.outEQ.SetSampleRate(rate)
	p.outGain.SetSampleRate(rate)
	p.clock = newClock(rate)
	p.clock.base = pos
	p.base = pos
	p.pulled.Store(0)
	p.bufferAt = 0
	return true
}

// decodeLoop owns one decoder session: it opens the source, runs the DSP chain
// over the decoded PCM and feeds the pipe until the generation is superseded.
func (p *Player) decodeLoop(ctx context.Context, gen uint64, src decode.Source, startAt time.Duration) {
	defer p.decWG.Done()

	if p.stale(gen) {
		return
	}
	p.mu.Lock()
	decoderName := p.cfg.Decoder
	p.mu.Unlock()

	// OpenFor with an empty name walks every backend in priority order and
	// retries the next one when the platform decoder cannot handle this
	// container/codec. An explicitly configured decoder is honoured as-is.
	stream, backend, err := decode.OpenFor(ctx, decoderName, src, p.decodeOptions())
	if err != nil {
		if p.stale(gen) {
			return
		}
		p.failGen(gen, fmt.Errorf("open %s: %w", src.Label(), err))
		return
	}
	if p.stale(gen) {
		_ = stream.Close()
		return
	}

	p.mu.Lock()
	if p.closed || p.gen.curLoad() != gen {
		p.mu.Unlock()
		_ = stream.Close()
		return
	}
	p.stream = stream
	p.decoderName = backend.Name()
	p.meta = stream.Meta()
	// The pipe must match what the decoder actually emits. That is the stream's
	// Format() (the source clock when adaptive rate is on, canonical 48 kHz
	// otherwise), not the container's Meta().
	srcCh := stream.Format().Channels
	if srcCh <= 0 {
		srcCh = p.meta.Channels
	}
	if srcCh <= 0 {
		srcCh = pcm.DefaultChannels
	}
	srcRate := stream.Format().SampleRate
	if srcRate <= 0 {
		srcRate = p.meta.SampleRate
	}
	if srcRate <= 0 {
		srcRate = pcm.DefaultSampleRate
	}
	seekable := p.meta.Seekable
	p.mu.Unlock()

	// The decoder keeps the source layout, and may now also keep its clock.
	// A session opened for the previous track cannot be retimed in place; it
	// is closed here, before any frame at the new rate can reach it.
	oldRate, retired, ok := p.detachOutputForRate(gen, srcRate)
	if !ok {
		_ = stream.Close()
		return
	}
	if retired {
		p.logf("output clock %d Hz -> %d Hz; reopening the session", oldRate, srcRate)
	}
	if !p.setStreamFormat(gen, srcCh, srcRate) {
		_ = stream.Close()
		return
	}

	// Seek **outside the player lock**: on an HTTP source this reads ranges from
	// the network and can stall for seconds. Holding mu here blocks every FFI
	// call the host makes on its UI thread (clock/snapshot/nextEvent) — the app
	// window stays painted while the main process is frozen and silent.
	if startAt > 0 {
		if !seekable {
			// The decoder cannot seek, so the audio will start at 0 no matter what
			// the caller asked for. The clock has to follow: Open already placed it
			// at startAt, and leaving it there is exactly the "progress bar sits on
			// the breakpoint while playback restarts from the top" bug (WMF used to
			// report unknown-length HTTP sources as unseekable).
			p.logf("source is not seekable; starting from the beginning instead of %s", startAt)
			p.mu.Lock()
			if !p.closed && p.gen.curLoad() == gen {
				p.clock.base = 0
				p.base = 0
			}
			p.mu.Unlock()
		} else if at, err := stream.Seek(startAt); err != nil {
			_ = stream.Close()
			if p.stale(gen) {
				return
			}
			// Same failure a user-initiated seek hits: a slow Range read in the
			// demuxer's index search leaves the context unusable. Rebuild the
			// decoder at the target instead of failing the load; the budget
			// keeps a permanently unseekable source from looping.
			if p.takeSeekRebuild() {
				// Honour a seek that arrived while this one was in flight:
				// the user's latest target is the position to rebuild at.
				target := startAt
				if next, ok := p.takeQueuedSeek(); ok {
					target = next.at
				}
				p.logf("initial seek to %s failed (%v); reopening the source at %s", startAt, err, target)
				if rerr := p.reopenIf(gen, 0, target, p.resumeIntent()); rerr != nil {
					p.failGen(gen, rerr)
				}
				return
			}
			// Retry budget spent. Last resort is an honest start from the top, not
			// killing a track that can still play. reopenIf(0) leaves the clock at 0.
			p.logf("initial seek to %s failed (%v); restarting from the beginning", startAt, err)
			if rerr := p.reopenIf(gen, 0, 0, p.resumeIntent()); rerr != nil {
				p.failGen(gen, rerr)
			}
			return
		} else {
			if p.stale(gen) {
				_ = stream.Close()
				return
			}
			// The decoder may land on an index point instead of the exact target.
			// Use where it actually is as the clock base, or the progress bar leads
			// the audio by however far the container rounded.
			p.mu.Lock()
			if !p.closed && p.gen.curLoad() == gen {
				p.clock.base = at
				p.base = at
			}
			p.mu.Unlock()
		}
	}

	p.mu.Lock()
	if p.closed || p.gen.curLoad() != gen {
		p.mu.Unlock()
		_ = stream.Close()
		return
	}
	if p.state == StateLoading {
		p.state = StateReady
	}
	snap := p.snapshotLocked()
	p.mu.Unlock()
	// publishFrom re-checks the generation: a new Open may have landed between
	// the check above and the broadcast. An old loaded must never wake the new
	// track's UI (the renderer would clear its spinner for a stream that is not
	// actually installed).
	if !p.publishFrom(gen, Event{Kind: KindLoaded, Name: "loaded", Snapshot: snap}) {
		_ = stream.Close()
		return
	}
	p.logf("loaded %s via %s (%s, %d Hz %d ch, %s)", src.Label(), backend.Name(),
		p.meta.Codec, p.meta.SampleRate, p.meta.Channels, p.meta.Duration)

	buf := make([]float32, 0, pcm.ChunkFrames*srcCh)
	defer p.retireLoopQuiet(gen)
	for {
		// Seeks are executed here: the decoder context is single-goroutine.
		// true means this generation must stop (rebuilt or superseded).
		if p.applyPendingSeek(gen, stream) {
			return
		}

		chunk, err := stream.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				p.markEOF(gen)
				// A seek may have been queued while the tail was draining.
				// This goroutine is the only reader, and it is about to exit;
				// hand the target back and restart there instead of silently
				// dropping it (the "seek near the end freezes playback" bug).
				// Guarded by this generation: if a track switch landed while the
				// tail drained, the new load owns the pipeline and an unguarded
				// reopen here would tear its stream down underneath it.
				if req, ok := p.retireLoop(gen); ok {
					if rerr := p.reopenIf(gen, 0, req.at, p.resumeIntent()); rerr != nil {
						p.failGen(gen, rerr)
					}
				}
				return
			}
			if p.stale(gen) {
				return
			}
			if p.rebuildAfterRead(gen, err) {
				return
			}
			p.failGen(gen, err)
			return
		}
		if p.stale(gen) {
			return
		}
		if chunk.Frames <= 0 {
			continue
		}
		ch := chunk.Format.Channels
		if ch <= 0 {
			ch = pcm.DefaultChannels
		}
		rate := chunk.Format.SampleRate
		if rate <= 0 {
			rate = p.pipelineRate()
		}
		// Raw/live sources sometimes only reveal their format on the first
		// decoded frame. Keep the pipe and DSP in sync when that happens; a
		// clock change also retires the device session, exactly like load.
		if format := p.pipe.Load().Format(); format.Channels != ch || format.SampleRate != rate {
			oldRate, retired, ok := p.detachOutputForRate(gen, rate)
			if !ok {
				return
			}
			if retired {
				p.logf("decoder clock changed: %d Hz -> %d Hz; reopening the session", oldRate, rate)
			}
			if !p.setStreamFormat(gen, ch, rate) {
				return
			}
		}
		n := chunk.Frames * ch
		buf = append(buf[:0], chunk.Data[:n]...)
		p.chain.Process(buf, ch)
		if _, err := p.pipe.Load().WriteFrames(gen, buf, chunk.Frames); err != nil {
			switch {
			case p.stale(gen), errors.Is(err, pcm.ErrPipeStale), errors.Is(err, pcm.ErrPipeClosed):
				return
			case errors.Is(err, pcm.ErrPipeInterrupted):
				// A seek or device switch dropped the buffer mid-write: throw
				// this chunk away and pick up the new position next round.
				p.logf("producer interrupted, dropping %d frames", chunk.Frames)
				continue
			default:
				p.failGen(gen, err)
				return
			}
		}
		p.decoded.Add(uint64(chunk.Frames))
		p.nudge()
	}

	// The stream is closed by the next generation's owner: hardStop and reopen
	// hand it over rather than racing this goroutine on the decoder context.
}

// applyPendingSeek performs the newest queued seek on the decoder owned by
// this generation. It returns true when this generation must stop: the decoder
// was rebuilt (a new loop owns it) or a newer generation took over.
//
// Running seeks here instead of on a goroutine per UI event is what keeps a
// progress-bar drag from queueing network seeks behind the stream lock. The
// channel holds one target, so at most one seek is in flight and the newest
// request always wins.
func (p *Player) applyPendingSeek(gen uint64, stream decode.Stream) bool {
	if p.stale(gen) {
		return true
	}
	req, ok := p.takeQueuedSeek()
	if !ok {
		return false
	}
	if p.stale(gen) {
		// This loop lost the pipeline after the pop; hand the target to the
		// new generation instead of swallowing it.
		p.requeueSeek(req)
		return true
	}
	// A newer Seek was issued while this one was queued: its target is already
	// in the channel (or in flight) and the clock already points there. Drop
	// this stale target rather than paying for a network seek nobody wants.
	if req.gen != p.gen.curSeek() {
		return false
	}
	p.mu.Lock()
	seekable := p.meta.Seekable
	p.clock.base = req.at
	p.mu.Unlock()
	p.pulled.Store(0)
	if !seekable {
		p.logf("source is not seekable, reloading at %s", req.at)
		if err := p.reopenIf(gen, 0, req.at, p.resumeIntent()); err != nil {
			p.failGen(gen, err)
		}
		return true
	}
	// Drop whatever the previous position left buffered: the producer may have
	// written a chunk between the Seek call and this point.
	p.pipe.Load().Reset()
	if at, err := stream.Seek(req.at); err != nil {
		p.logf("in-place seek to %s failed: %v", req.at, err)
		// A failed seek leaves the demuxer undefined; rebuild at the newest
		// target instead of killing the track. If another drag arrived while
		// the seek was in flight, rebuild there.
		target := req.at
		if next, ok := p.takeQueuedSeek(); ok {
			target = next.at
		}
		if rerr := p.rebuildAfterSeek(gen, target, err); rerr != nil {
			p.failGen(gen, rerr)
		}
		return true
	} else {
		// Same as the initial seek: the container may land on an index point
		// rather than the exact target. The clock was optimistically set to
		// req.at above; pin it to what the decoder actually reached.
		p.mu.Lock()
		if !p.closed && p.gen.curLoad() == gen {
			p.clock.base = at
			p.base = at
		}
		p.mu.Unlock()
	}
	p.nudge()
	p.logf("seeked to %s", req.at)
	return false
}

func (p *Player) decodeOptions() decode.Options {
	p.mu.Lock()
	followSource := p.cfg.AdaptiveRate
	p.mu.Unlock()
	return decode.Options{
		ChunkFrames:     pcm.ChunkFrames,
		OpenTimeout:     15 * time.Second,
		ProbeBytes:      1 << 20,
		AnalyzeDuration: 2 * time.Second,
		FollowSource:    followSource,
		Log:             p.cfg.Log,
	}
}

func (p *Player) stale(gen uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed || gen != p.gen.curLoad()
}

// markEOF records end of stream so the monitor can finish on drain.
func (p *Player) markEOF(gen uint64) {
	if p.stale(gen) {
		return
	}
	p.mu.Lock()
	p.eof = true
	p.mu.Unlock()
	p.pipe.Load().Close()
	p.nudge()
	p.logf("decoder reached end of stream")
}

func (p *Player) failGen(gen uint64, err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if p.closed || gen != p.gen.curLoad() {
		p.mu.Unlock()
		return
	}
	p.err = err
	p.state = StateFailed
	p.wantPlay = false
	snap := p.snapshotLocked()
	p.mu.Unlock()
	p.publishFrom(gen, Event{Kind: KindFailed, Name: "failed", Err: err.Error(), Snapshot: snap})
	if p.cfg.OnError != nil {
		p.cfg.OnError(err)
	}
}

// ensureOutputLocked opens the device session lazily: New() must not grab an
// audio endpoint, otherwise a headless process could never even construct
// a player. The caller must hold outputMu;
// it returns the load generation that owns the installed session so callers
// never start a session on behalf of a load that has already been superseded.
func (p *Player) ensureOutputLocked(deviceID string) (uint64, error) {
	// Serialise opens, but never hold p.mu across output.Open: PipeWire stream
	// creation waits on the session manager and can block arbitrarily. With mu
	// held there, every FFI call from the host (clock/snapshot/nextEvent) parks
	// on the Electron main thread — the window keeps painting, audio never
	// starts, and switching backend appears dead.
	p.openMu.Lock()
	defer p.openMu.Unlock()

	p.mu.Lock()
	if p.out != nil {
		gen := p.gen.curLoad()
		p.mu.Unlock()
		return gen, nil
	}
	if p.closed {
		p.mu.Unlock()
		return 0, ErrClosed
	}
	startGen := p.gen.curLoad()
	driverName := p.cfg.Driver
	periodFrames := p.cfg.PeriodFrames
	appName := p.cfg.AppName
	streamName := p.cfg.StreamName
	adaptive := p.cfg.AdaptiveRate && p.cfg.SwitchDeviceRate && !p.rateSwitchSlow
	logf := p.cfg.Log
	// Negotiate against what the decoder actually feeds the pipe, not the
	// container metadata (wasm downmixes, native preserves). The rate is the
	// pipe's clock: the source rate with adaptive playback, 48 kHz otherwise.
	pipeFmt := p.pipe.Load().Format()
	epoch := p.gen.curEpoch()
	sourceCh := pipeFmt.Channels
	if sourceCh <= 0 {
		sourceCh = p.meta.Channels
	}
	stream := p.stream
	rate := pipeFmt.SampleRate
	if rate <= 0 {
		rate = pcm.DefaultSampleRate
	}
	p.mu.Unlock()

	// The real layout of what the decoder feeds the pipe, when it reports one.
	// PipeWire needs it to describe a multichannel stream: without a channel
	// map it keeps only the front pair and drops the rest.
	layout := sourceLayout(stream, sourceCh)

	// Device enumeration can be slow (WASAPI/Core Audio); do it after releasing
	// p.mu so FFI calls from the main thread never wait on it.
	if driverName == "" {
		if d, err := output.Default(); err == nil {
			driverName = d.Name()
		}
	}
	outCh := outputChannelPlan(driverName, deviceID, sourceCh, layout)
	opts := output.Options{
		DeviceID:     deviceID,
		Format:       pcm.Format{SampleRate: rate, Channels: outCh},
		Layout:       layout,
		PeriodFrames: periodFrames,
		AppName:      appName,
		StreamName:   streamName,
		AdaptiveRate: adaptive,
		Source:       p,
		OnUnderrun:   func(int) { p.onUnderrun() },
		OnError: func(err error) {
			if err != nil {
				p.fail(err)
			}
		},
		Log: logf,
	}

	out, driver, err := output.Open(driverName, opts)
	if err != nil && outCh > pcm.DefaultChannels {
		// Shared-mode endpoints on Windows/macOS are fixed to their mix format;
		// asking for 12 channels there can fail outright. Keep the track (the
		// decoder still has all channels) and fold it to stereo instead.
		p.logf("output open at %d ch failed (%v); retrying stereo", outCh, err)
		outCh = pcm.DefaultChannels
		opts.Format.Channels = outCh
		opts.Layout = nil
		out, driver, err = output.Open(driverName, opts)
	}
	if err != nil {
		p.mu.Lock()
		superseded := p.closed || p.gen.curLoad() != startGen
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return 0, ErrClosed
		}
		if superseded {
			return 0, errOutputStale
		}
		return 0, err
	}
	var installed bool
	defer func() {
		if !installed {
			_ = out.Stop()
			_ = out.Close()
		}
	}()

	dev := out.Device()
	if dev.ID == "" {
		// Remember the concrete endpoint even when the default was requested:
		// the device watcher needs an identity to check for disappearance.
		if devs, err := driver.Devices(); err == nil {
			for _, d := range devs {
				if d.Default || dev.Name == "" {
					dev = d
					break
				}
			}
		}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, ErrClosed
	}
	if p.out != nil {
		// Another caller won the race while we were opening; drop ours.
		gen := p.gen.curLoad()
		p.mu.Unlock()
		return gen, nil
	}
	if p.gen.curEpoch() != epoch || p.pipe.Load().Format().SampleRate != pipeFmt.SampleRate {
		// The decoder moved to another clock while this session was opening.
		// Keeping it would feed new-rate frames to an old-rate stream.
		p.mu.Unlock()
		return 0, errOutputStale
	}
	p.out = out
	p.driver = driver
	p.cfg.Driver = driver.Name()
	p.device = dev
	p.outChannels.Store(int32(outCh))
	gen := p.gen.curLoad()
	p.mu.Unlock()
	installed = true

	p.logf("output %s opened on %q (latency %s)", driver.Name(), dev.Name, out.Latency())
	return gen, nil
}

// sourceLayout reports the layout of what the decoder feeds the pipe: the
// stream's own (decode.Layouter), else FFmpeg's default for the channel count.
// It returns nil when neither can describe the channels.
func sourceLayout(stream decode.Stream, channels int) pcm.Layout {
	if l, ok := stream.(decode.Layouter); ok {
		if lay := l.Layout(); len(lay) == channels && lay.Known() {
			return lay
		}
	}
	if lay := pcm.DefaultLayout(channels); lay.Known() {
		return lay
	}
	return nil
}

// outputChannelPlan picks the channel count for a new endpoint. Multichannel
// sources are kept intact when the backend can carry them; otherwise the
// player folds them to stereo in Read (never in the decoder — swresample
// cannot rematrix unknown layouts such as 7.1.4 Opus).
func outputChannelPlan(driverName, deviceID string, sourceCh int, layout pcm.Layout) int {
	if sourceCh <= pcm.DefaultChannels {
		return pcm.DefaultChannels
	}
	switch driverName {
	case "pipewire":
		// Keep every channel only when the stream can be described: PipeWire
		// drops every channel past the front pair of a stream without a
		// channel map (a 4-channel Ogg — QQ Music's 640 tier — came out as its
		// first two channels only). With a known layout the driver sets
		// SPA_FORMAT_AUDIO_position and PipeWire's own mixer folds it to the
		// sink; without one, fold here, where pcm's downmix table keeps every
		// channel audible.
		if layout != nil && len(layout) == sourceCh {
			return sourceCh
		}
		return pcm.DefaultChannels
	case "null":
		return pcm.DefaultChannels
	}
	d, ok := output.Lookup(driverName)
	if !ok {
		return pcm.DefaultChannels
	}
	devs, err := d.Devices()
	if err != nil {
		return pcm.DefaultChannels
	}
	target := output.Device{}
	for _, dev := range devs {
		if deviceID != "" && dev.ID == deviceID {
			target = dev
			break
		}
		if target.ID == "" && dev.Default {
			target = dev
		}
	}
	if target.ID == "" && len(devs) > 0 {
		target = devs[0]
	}
	maxCh := 0
	for _, f := range target.Formats {
		if f.Channels > maxCh {
			maxCh = f.Channels
		}
	}
	if maxCh >= sourceCh {
		return sourceCh
	}
	return pcm.DefaultChannels
}

// startDevice primes the output and reports the transition. It returns an
// error when no session could be handed to the device, so the caller can leave
// the state machine somewhere it will try again: "playing" with a stopped
// endpoint is the one combination that never recovers on its own, because the
// monitor only starts devices from Loading/Ready and nothing pulls frames to
// trigger an underrun.
func (p *Player) startDevice(gen uint64) error {
	p.outputMu.Lock()
	defer p.outputMu.Unlock()

	p.mu.Lock()
	if p.closed || p.gen.curLoad() != gen {
		p.mu.Unlock()
		return ErrNotRunning
	}
	out := p.out
	deviceID := p.cfg.DeviceID
	p.mu.Unlock()
	if out == nil {
		openedGen, err := p.ensureOutputLocked(deviceID)
		if err != nil {
			if errors.Is(err, errOutputStale) || errors.Is(err, ErrClosed) {
				return ErrNotRunning
			}
			p.mu.Lock()
			stale := p.closed || p.gen.curLoad() != gen
			p.mu.Unlock()
			if stale {
				return ErrNotRunning
			}
			p.failGen(gen, err)
			return err
		}
		p.mu.Lock()
		if p.closed || p.gen.curLoad() != openedGen {
			// The load changed again while the session was opening; the new
			// load's own start attempt will open/start what it needs.
			p.mu.Unlock()
			return ErrNotRunning
		}
		out = p.out
		gen = openedGen
		p.mu.Unlock()
	}
	// Close or a device rebuild can drop the session between ensureOutput
	// returning and this read: nothing was started, say so.
	if out == nil {
		return ErrNotRunning
	}
	if err := out.Start(); err != nil {
		p.mu.Lock()
		replaced := p.closed || p.out != out || p.gen.curLoad() != gen
		detached := false
		if !replaced && p.out == out {
			// A failed output may be stuck in a terminal state (purego-pipewire
			// errors are terminal until the session is reopened). Drop it so the
			// next attempt opens a fresh endpoint instead of failing forever.
			p.out = nil
			p.gen.nextEpoch()
			detached = true
		}
		p.mu.Unlock()
		if replaced {
			// A track/rate change retired this session while it was starting.
			// The monitor opens the new one; this is not a playback failure.
			return ErrNotRunning
		}
		if detached {
			_ = out.Stop()
			_ = out.Close()
		}
		p.failGen(gen, fmt.Errorf("output start: %w", err))
		return err
	}
	// Start() may return after a track/rate change retired the session. Do not
	// leave a running stream that nobody will drain.
	p.mu.Lock()
	sameLoad := !p.closed && p.out == out && p.gen.curLoad() == gen
	if sameLoad {
		p.outStart = time.Now()
		p.outStartFrames = p.pulled.Load()
	}
	replaced := p.closed || p.out != out
	p.mu.Unlock()
	if replaced {
		_ = out.Stop()
		_ = out.Close()
		return ErrNotRunning
	}
	if sameLoad {
		p.publishFrom(gen, Event{Kind: KindPlaying, Name: "playing"})
	}
	return nil
}

// requestDeviceStart primes the output on its own goroutine. The monitor must
// not wait for it: PipeWire stream creation goes through the session manager
// and WASAPI activation through the audio service, and either can take seconds
// or never answer at all. A monitor parked in there is not a slow start, it is
// the whole state machine gone — preroll never turns into playing, EOF never
// turns into ended, and every later track change stays silent.
//
// Single-flight by design: the attempt stays claimed while it runs, so a dead
// endpoint cannot stack one blocked open after another behind the other.
func (p *Player) requestDeviceStart(gen uint64) {
	p.mu.Lock()
	if p.closed || p.gen.curLoad() != gen {
		p.mu.Unlock()
		return
	}
	if p.startingGen == gen {
		p.mu.Unlock()
		return
	}
	p.startingGen = gen
	p.mu.Unlock()
	go func() {
		err := p.startDevice(gen)
		p.mu.Lock()
		if p.startingGen == gen {
			p.startingGen = 0
		}
		current := !p.closed && p.gen.curLoad() == gen
		if err != nil && current && p.state == StatePlaying {
			// The endpoint never came up (closed under us, or a rebuild owns
			// it). Hand the state back to Ready so the next tick tries again;
			// leaving it Playing freezes the timeline in silence with nothing
			// to recover it.
			p.state = StateReady
		}
		p.mu.Unlock()
		if err != nil {
			p.logf("device start failed: %v", err)
			if current {
				p.nudge()
			}
		}
	}()
}

// onUnderrun converts a device-side gap into a buffering transition.
func (p *Player) onUnderrun() {
	p.mu.Lock()
	if p.closed || p.state != StatePlaying {
		p.mu.Unlock()
		return
	}
	p.state = StateBuffering
	p.bufferAt = p.pulled.Load()
	p.mu.Unlock()
	p.publish(Event{Kind: KindBuffering, Name: "buffering"})
}

// monitor is the single state machine goroutine: preroll, buffering, drain,
// deferred fades and device health.
func (p *Player) monitor() {
	defer p.monWG.Done()
	tick := time.NewTicker(p.cfg.MonitorInterval)
	defer tick.Stop()
	devTick := time.NewTicker(p.cfg.DevicePolling)
	defer devTick.Stop()

	for {
		select {
		case <-p.quit:
			return
		case <-p.wake:
			p.evaluate()
		case <-tick.C:
			p.evaluate()
		case <-devTick.C:
			p.checkDevice()
		}
	}
}

func (p *Player) evaluate() {
	p.checkRateSwitch()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	// A queued fade-out finished: run the deferred action now.
	if p.pending != nil && p.chain.FadeDone() {
		done := p.pending
		p.pending = nil
		p.mu.Unlock()
		done()
		return
	}

	avail := p.pipe.Load().Available()
	period := p.cfg.PeriodFrames
	preroll := p.prerollFrames()
	switch p.state {
	case StateLoading, StateReady:
		// After an in-place seek the output session is already running. Waiting
		// for the full preroll again is wrong there: WinRT produces at real
		// time, so the pipe can stay below the preroll depth forever even while
		// frames reach the device. Frames actually pulled are the truth.
		if p.wantPlay && (avail >= preroll || p.eof || p.framesPulledSince(period)) {
			gen := p.gen.curLoad()
			p.state = StatePlaying
			p.mu.Unlock()
			p.requestDeviceStart(gen)
			return
		}
	case StateBuffering:
		if avail >= preroll/2 || p.framesPulledSince(period) {
			p.state = StatePlaying
			p.mu.Unlock()
			p.publish(Event{Kind: KindReady, Name: "ready"})
			return
		}
		if p.eof && avail == 0 {
			p.finishLocked()
			return
		}
	case StatePlaying:
		if p.eof && avail == 0 {
			p.finishLocked()
			return
		}
	default:
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
}

// checkRateSwitch latches a slow device-clock switch so later tracks resample.
func (p *Player) checkRateSwitch() {
	slow := false
	p.mu.Lock()
	if !p.outStart.IsZero() && p.state == StatePlaying &&
		p.cfg.AdaptiveRate && p.cfg.SwitchDeviceRate && !p.rateSwitchSlow {
		switch {
		case p.pulled.Load() > p.outStartFrames:
			p.outStart = time.Time{}
		case time.Since(p.outStart) >= 700*time.Millisecond:
			p.rateSwitchSlow = true
			p.outStart = time.Time{}
			slow = true
		}
	}
	p.mu.Unlock()
	if slow {
		p.logf("graph clock switch did not start within 700ms; using PipeWire resampling for the rest of this session")
	}
}

// framesPulledSince reports whether the device has consumed at least one
// period's worth of audio since the pipeline entered buffering. A device-side
// underrun calls onUnderrun; this is the matching recovery signal for decoders
// that produce at playback rate instead of filling the whole pipe.
func (p *Player) framesPulledSince(period int) bool {
	if period <= 0 {
		period = pcm.ChunkFrames
	}
	return p.pulled.Load() >= p.bufferAt+uint64(period)
}

// finishLocked transitions to Ended; the caller must hold p.mu.
func (p *Player) finishLocked() {
	out := p.out
	gen := p.gen.curLoad()
	p.state = StateEnded
	p.wantPlay = false
	snap := p.snapshotLocked()
	p.mu.Unlock()
	// The output is shared by every load. A close can block while the user has
	// already started the next track; stopping the session then would freeze
	// the new stream, so only the generation that still owns it may do so.
	stoppedOutput := false
	if out != nil {
		p.outputMu.Lock()
		p.mu.Lock()
		stale := p.closed || p.gen.curLoad() != gen
		p.mu.Unlock()
		if !stale {
			_ = out.Stop()
			stoppedOutput = true
		}
		p.outputMu.Unlock()
	}
	if !p.publishFrom(gen, Event{Kind: KindEnded, Name: "ended", Snapshot: snap}) && stoppedOutput {
		p.resumeAfterSupersededStop(gen)
	}
	p.logf("playback ended")
}

// checkDevice watches for a disappeared endpoint, or the system default moving
// to another device while we follow it, and reopens without losing position.
func (p *Player) checkDevice() {
	p.mu.Lock()
	if p.closed || p.out == nil {
		p.mu.Unlock()
		return
	}
	state := p.state
	driver := p.driver
	current := p.device
	following := p.cfg.DeviceID == ""
	p.mu.Unlock()
	if state != StatePlaying && state != StateBuffering && state != StatePaused {
		return
	}
	if driver == nil {
		return
	}
	devs, err := driver.Devices()
	if err != nil {
		p.logf("device poll failed: %v", err)
		return
	}
	present := false
	var fallback output.Device
	for _, d := range devs {
		if d.ID == current.ID {
			present = true
		}
		if d.Default {
			fallback = d
		}
	}
	if present && (!following || fallback.ID == "" || fallback.ID == current.ID) {
		return
	}
	target := current
	if !present || following {
		target = fallback
	}
	p.logf("output %q no longer usable, switching to %q", current.Name, target.Name)
	p.publish(Event{Kind: KindDeviceLost, Name: "device-lost"})
	if err := p.rebuildOutput(target.ID); err != nil {
		if errors.Is(err, errOutputStale) {
			// A track switch moved the clock while the device was reopening.
			// Leave the session closed; the monitor opens it at the new rate.
			p.mu.Lock()
			if !p.closed && p.state == StatePlaying {
				p.state = StateReady
			}
			p.mu.Unlock()
			p.nudge()
			return
		}
		p.fail(fmt.Errorf("recover device: %w", err))
		return
	}
	p.mu.Lock()
	p.cfg.DeviceID = ""
	if following {
		// Keep following the system default rather than pinning the new one.
		p.cfg.DeviceID = ""
	} else {
		p.cfg.DeviceID = target.ID
	}
	pos := p.clock.position(p.pulled.Load())
	p.pulled.Store(0)
	p.bufferAt = 0
	p.clock = newClock(p.pipelineRate())
	p.clock.base = pos
	p.wantPlay = state == StatePlaying || state == StateBuffering
	p.state = StateReady
	p.mu.Unlock()
	p.pipe.Load().Reset()
	p.pipe.Load().Interrupt()
	if p.wantPlay {
		p.nudge()
	}
	p.publish(Event{Kind: KindDeviceChanged, Name: "device-changed"})
}

// snapshotLocked builds the public state view; the caller must hold p.mu.
func (p *Player) snapshotLocked() Snapshot {
	snap := Snapshot{
		State:         p.state,
		Generation:    p.gen.curLoad(),
		Position:      p.clock.position(p.pulled.Load()),
		Duration:      p.meta.Duration,
		Buffered:      p.bufferedLocked(),
		Volume:        p.volume,
		Muted:         p.muted,
		Decoder:       p.decoderName,
		Codec:         p.meta.Codec,
		SampleRate:    p.pipelineRate(),
		Channels:      snapshotChannels(p.meta.Channels),
		Live:          p.meta.Live,
		FramesWritten: p.pulled.Load(),
		Drops:         p.pipe.Load().Dropped(),
	}
	if p.out != nil {
		snap.Driver = p.out.Device().Driver
		if snap.Driver == "" && p.driver != nil {
			snap.Driver = p.driver.Name()
		}
		snap.Device = p.device.Name
		snap.Underruns = p.out.Underruns()
		snap.Latency = p.out.Latency()
	}
	if p.err != nil {
		snap.Error = p.err.Error()
	}
	level := p.chain.LevelPeek()
	snap.PeakL, snap.PeakR = dbOf(level.PeakL), dbOf(level.PeakR)
	snap.Clips = level.Clips
	return snap
}

// snapshotChannels keeps the reported layout honest: the decoder preserves the
// source count, so a 12-channel Opus reports 12 even when Read folds it to a
// 2-channel endpoint.
func snapshotChannels(n int) int {
	if n <= 0 {
		return pcm.DefaultChannels
	}
	return n
}

func dbOf(v float64) float64 {
	if v <= 0 {
		return -120
	}
	db := 20 * math.Log10(v)
	if db < -120 {
		return -120
	}
	return db
}

// bufferedLocked converts the pipe occupancy into a duration.
func (p *Player) bufferedLocked() time.Duration {
	frames := float64(p.pipe.Load().Available())
	rate := p.pipelineRate()
	return time.Duration(frames / float64(rate) * float64(time.Second))
}
