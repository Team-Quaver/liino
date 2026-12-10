// Package decode defines the decoder boundary of the Liino pipeline.
//
// A Backend turns a Source into a Stream of float32 PCM at 48 kHz (or at the
// source rate when Options.FollowSource is set), keeping the source's channel
// count (see package pcm). Everything downstream - DSP, buffering, device
// output - only ever sees that shape, so adding a decoder never touches the
// playback engine. The player
// folds channels to the endpoint's layout when they differ; decoders must not
// downmix themselves, because swresample cannot rematrix layouts it does not
// know (7.1.4 Opus reports 12 channels with no layout).
//
// Six backends ship with Liino:
//
//   - winrt: Windows.Media.Core/AudioGraph (Windows only). It reaches the
//     Store codec package ("Web Media Extensions"), whose AppX media source
//     the legacy Source Reader cannot activate. On Windows it is the default
//     path (Store codecs, Ogg Vorbis/Opus, and HTTP FLAC seeking).
//   - wmf: Windows Media Foundation's Source Reader (Windows only). It reaches
//     the OS codec pack in-process, so MP3/AAC/FLAC/ALAC/WMA and anything else
//     the machine already supports decode without shipping FFmpeg. It is the
//     Windows fallback when WinRT cannot open the source.
//   - avf: AVFoundation + CoreMedia (macOS only). AVAssetReader decodes through
//     the same Core Audio codecs Finder/QuickTime use.
//   - ogg: pure Go Ogg Vorbis/Opus (macOS only). AVFoundation has no Ogg
//     demuxer, so this runs between it and ffgo and needs neither FFmpeg nor
//     Node: jfreymuth/oggvorbis handles Vorbis, thesyncim/gopus handles Opus
//     including multistream layouts such as 7.1.4.
//   - native: ffgo, pure Go bindings that dlopen the system FFmpeg
//     (libavformat/libavcodec/libavutil/libswresample) through purego. No CGO,
//     no bundled FFmpeg binaries. It is the primary backend on Linux and the
//     fallback everywhere else, covering containers/codecs the OS lacks
//     (Ogg/Opus, APE, DSD, 7.1.4 Opus, ...).
//   - wasm: a libav.js helper process (Node) that emits PCM over a pipe, used
//     where no FFmpeg is available and a bundled runtime is acceptable.
//
// Platform backends are preferred by priority, but no OS decoder covers every
// container Quaver serves. OpenAuto therefore walks the registry per source:
// Guard.Supports skips backends that cannot possibly work, and a backend that
// fails with ErrUnsupported hands the source to the next one.
package decode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/team-quaver/liino/pcm"
)

// Canonical format produced by every decoder.
var Canonical = pcm.DefaultFormat()

// Errors shared by decoder backends.
var (
	// ErrNoBackend is returned when no decoder backend can run in this process.
	ErrNoBackend = errors.New("decode: no decoder backend available")
	// ErrUnavailable is returned by a backend whose runtime is missing.
	ErrUnavailable = errors.New("decode: backend unavailable")
	// ErrSeekUnsupported is returned when a stream cannot seek.
	ErrSeekUnsupported = errors.New("decode: seek not supported")
	// ErrNotOpen is returned for operations on a closed stream.
	ErrNotOpen = errors.New("decode: stream not open")
	// ErrTimeout reports a probe/open timeout.
	ErrTimeout = errors.New("decode: open timeout")
	// ErrBadFormat is returned when neither the container nor the decoded
	// frames reveal a usable sample rate and channel count. Resampling cannot
	// start without them, so failing loudly beats feeding garbage downstream.
	ErrBadFormat = errors.New("decode: cannot determine source audio format")
	// ErrUnsupported is returned by a backend that recognised the source but
	// cannot decode it here - a container or codec the OS does not ship, a
	// byte-stream source where the platform API needs a URL. OpenAuto treats it
	// as a request to try the next registered backend instead of failing the
	// track.
	ErrUnsupported = errors.New("decode: source not supported by backend")
)

// Source describes what to decode.
//
// Exactly one of URI or Reader is used. URI accepts absolute paths, file://
// URLs, and whatever the underlying container demuxer understands (http(s),
// tcp, pipe:). Reader is for hosts that already hold the byte stream - Quaver
// resolves signed cloud-drive URLs in Node and pipes the bytes down, so the
// decoder never needs to know about cookies or range headers.
type Source struct {
	URI     string
	Reader  io.Reader
	Format  string            // container hint, e.g. "mp3", "flac"
	Options map[string]string // backend specific knobs (see Options)
	Title   string
}

// IsStream reports whether the source is a pull-based byte stream.
func (s Source) IsStream() bool { return s.Reader != nil }

// IsLive reports whether the source is a radio-style endless stream.
func (s Source) IsLive() bool {
	switch {
	case s.Options["live"] == "1", s.Options["live"] == "true":
		return true
	case strings.HasPrefix(s.URI, "udp://"), strings.HasSuffix(s.URI, ".m3u8"):
		return true
	default:
		return false
	}
}

// Meta describes a decoded stream.
type Meta struct {
	Codec      string
	BitRate    int64
	SampleRate int
	Channels   int
	Duration   time.Duration // 0 when unknown (live streams)
	Seekable   bool
	Live       bool
}

// Stream is an open decoder session. Implementations are not safe for
// concurrent use; the engine owns exactly one goroutine per stream.
type Stream interface {
	// Format is canonical 48 kHz float32 at the source channel count.
	Format() pcm.Format
	// Meta returns container information valid from Open onwards.
	Meta() Meta
	// Read returns the next chunk of PCM, or io.EOF at the end of the stream.
	Read() (pcm.Chunk, error)
	// Seek moves to t and reports the position actually reached.
	Seek(t time.Duration) (time.Duration, error)
	// Close releases the decoder.
	Close() error
}

// Layouter is an optional Stream extension: the real channel layout of the
// decoded frames, in data order. A stream that does not implement it is
// assumed to carry pcm.DefaultLayout for its channel count.
type Layouter interface {
	Layout() pcm.Layout
}

// Options tunes opening behaviour. Zero values mean backend defaults.
type Options struct {
	// ProbeBytes limits how many bytes the demuxer may inspect.
	ProbeBytes int
	// AnalyzeDuration bounds stream analysis for stubborn containers.
	AnalyzeDuration time.Duration
	// OpenTimeout bounds the whole Open call; 0 means no limit.
	OpenTimeout time.Duration
	// ChunkFrames is the preferred frame count per returned chunk.
	ChunkFrames int
	// SampleRate is the rate the backend should produce. Zero means the
	// canonical 48 kHz; it is ignored when FollowSource is set.
	SampleRate int
	// FollowSource asks the backend to keep the decoded source clock instead of
	// resampling to a fixed rate. Backends that cannot change their output rate
	// ignore it and keep producing their canonical format.
	FollowSource bool
	// Log receives backend diagnostics when non-nil.
	Log func(string)
}

// Backend is one decoder implementation.
type Backend interface {
	// Name is the stable identifier used in config and events.
	Name() string
	// Priority orders backends for the default pick (lower wins).
	Priority() int
	// Probe reports whether the backend can decode in this process right now,
	// plus a human-readable note for the UI and logs.
	Probe() (ok bool, note string)
	// Open starts decoding src. ctx cancels a slow open. A backend that cannot
	// handle src's container/codec returns ErrUnsupported so the caller can
	// fall back to the next one.
	Open(ctx context.Context, src Source, opts Options) (Stream, error)
}

// Guard is an optional Backend extension. It lets a backend reject a source
// before Open pays for a URL fetch, a media-source creation, or a helper
// process. OpenAuto consults it before every attempt.
type Guard interface {
	Supports(src Source) (ok bool, reason string)
}

// Reporter is an optional Backend extension used by diagnostics. Codecs lists
// the audio codecs this backend can actually decode in this process, so the
// settings UI can explain why a track needs another backend. It must be cheap
// after the first call and must not decode media.
type Reporter interface {
	Codecs() []string
}

// SourcePriority is an optional Backend extension. It lets a backend move
// itself for a specific source without changing the global order. The Windows
// OS backends are ordered for "no system FFmpeg" (WinRT first); when FFmpeg is
// available it is the better Ogg decoder because it seeks by byte range instead
// of asking the real-time MediaSource/AudioGraph to reposition.
type SourcePriority interface {
	PriorityFor(Source) int
}

var (
	registryMu sync.RWMutex
	registry   = map[string]Backend{}
)

// Register makes a backend available process-wide. Backends call it from init.
func Register(b Backend) {
	if b == nil {
		return
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[b.Name()] = b
}

// Unregister removes a backend (tests only).
func Unregister(name string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	delete(registry, name)
}

// Lookup finds a backend by name.
func Lookup(name string) (Backend, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	b, ok := registry[name]
	return b, ok
}

// Backends lists every registered backend sorted by priority then name.
func Backends() []Backend {
	registryMu.RLock()
	out := make([]Backend, 0, len(registry))
	for _, b := range registry {
		out = append(out, b)
	}
	registryMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority() != out[j].Priority() {
			return out[i].Priority() < out[j].Priority()
		}
		return out[i].Name() < out[j].Name()
	})
	return out
}

// backendsFor orders the registry for one source. Base priority still decides
// the normal case; SourcePriority may override it per container.
func backendsFor(src Source) []Backend {
	out := Backends()

	sort.SliceStable(out, func(i, j int) bool {
		return priorityFor(out[i], src) < priorityFor(out[j], src)
	})

	return out
}

func priorityFor(b Backend, src Source) int {
	if p, ok := b.(SourcePriority); ok {
		return p.PriorityFor(src)
	}

	return b.Priority()
}

// Default returns the highest-priority backend that can actually run.
func Default() (Backend, error) {
	for _, b := range Backends() {
		if ok, _ := b.Probe(); ok {
			return b, nil
		}
	}
	return nil, ErrNoBackend
}

// Status describes one backend for diagnostics.
type Status struct {
	Name      string   `json:"name"`
	Priority  int      `json:"priority"`
	Available bool     `json:"available"`
	Note      string   `json:"note,omitempty"`
	Codecs    []string `json:"codecs,omitempty"`
}

// Statuses reports all backends, for the settings UI and the doctor command.
func Statuses() []Status {
	out := make([]Status, 0, len(registry))
	for _, b := range Backends() {
		ok, note := b.Probe()
		st := Status{Name: b.Name(), Priority: b.Priority(), Available: ok, Note: note}
		if r, ok := b.(Reporter); ok {
			st.Codecs = r.Codecs()
		}
		out = append(out, st)
	}
	return out
}

// OpenWith opens src on the named backend. An empty name means auto: the
// backend registry is walked in priority order, with per-source fallback (see
// OpenAuto).
func OpenWith(ctx context.Context, name string, src Source, opts Options) (Stream, Backend, error) {
	if name == "" {
		return OpenAuto(ctx, src, opts)
	}
	b, err := resolve(name)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := withOpenTimeout(ctx, opts)
	defer cancel()
	st, err := b.Open(ctx, src, opts)
	if err != nil {
		return nil, b, err
	}
	return st, b, nil
}

// OpenAuto opens src with the first backend that can actually decode it.
//
// Priority picks the preferred backend, but platform decoders do not cover
// every container: Media Foundation and AVFoundation both lack Ogg/Opus and
// several lossless formats. A backend may also shift its rank for one source
// (SourcePriority) - Windows prefers FFmpeg for HTTP Ogg when it is present.
// A backend therefore either rejects the source up front (Guard.Supports) or
// returns ErrUnsupported from Open, and the next backend is tried. Errors that
// are not "unsupported" are still recorded and the walk continues, because a
// platform decoder can fail on a file FFmpeg reads cleanly. The joined error is
// returned only when every candidate failed.
func OpenAuto(ctx context.Context, src Source, opts Options) (Stream, Backend, error) {
	ctx, cancel := withOpenTimeout(ctx, opts)
	defer cancel()

	var errs []error
	for _, b := range backendsFor(src) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if ok, note := b.Probe(); !ok {
			if note != "" {
				errs = append(errs, fmt.Errorf("%s: %s", b.Name(), note))
			}
			continue
		}
		if g, ok := b.(Guard); ok {
			if ok, note := g.Supports(src); !ok {
				if note != "" {
					errs = append(errs, fmt.Errorf("%s: %s", b.Name(), note))
				}
				continue
			}
		}
		st, err := b.Open(ctx, src, opts)
		if err == nil {
			return st, b, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
		if ctx.Err() != nil {
			break
		}
	}
	if len(errs) == 0 {
		return nil, nil, ErrNoBackend
	}
	return nil, nil, errors.Join(errs...)
}

// OpenFor resolves the configured decoder. An empty name means per-source
// auto-selection with fallback; an explicit name disables fallback, because
// the user asked for that backend.
func OpenFor(ctx context.Context, name string, src Source, opts Options) (Stream, Backend, error) {
	return OpenWith(ctx, name, src, opts)
}

func withOpenTimeout(ctx context.Context, opts Options) (context.Context, context.CancelFunc) {
	if opts.OpenTimeout > 0 {
		return context.WithTimeout(ctx, opts.OpenTimeout)
	}
	return ctx, func() {}
}

func resolve(name string) (Backend, error) {
	if name == "" {
		return Default()
	}
	b, ok := Lookup(name)
	if !ok {
		return nil, ErrNoBackend
	}
	if ok, note := b.Probe(); !ok {
		if note != "" {
			return nil, errors.New(note)
		}
		return nil, ErrUnavailable
	}
	return b, nil
}

// Label returns a short, log-safe description of the source.
func (s Source) Label() string {
	switch {
	case s.Title != "":
		return s.Title
	case s.URI != "":
		return s.URI
	case s.Reader != nil:
		return "stream"
	default:
		return "<empty>"
	}
}
