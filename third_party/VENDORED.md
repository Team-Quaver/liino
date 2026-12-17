# Vendored third-party code

## ffgo

- Upstream: <https://github.com/obinnaokechukwu/ffgo> (tag `v0.1.1`, module path
  later renamed to `github.com/nonibytes/ffgo`, which no longer resolves on the
  proxy — the repository and the declared module path disagree, so the version
  cannot be required normally).
- License: Apache-2.0. The upstream `LICENSE` is kept verbatim in `ffgo/`.
- Copyright: upstream authors. This is a *fork*, not a relicense: Liino is
  AGPL-3.0-only, the fork stays Apache-2.0, and the two are combined inside the
  AGPL work as permitted by Apache-2.0 §4.
- Import path: `github.com/team-quaver/ffgo`, wired through a `replace` in
  `go.mod`. Any consumer that pulls Liino as a module dependency must add the
  same replace, or point at a published Team-Quaver fork.

### Modifications

1. `internal/dl` (new): single loader entry point `Open`/`Close`.
   - `dl_unix.go` keeps upstream behaviour (`purego.Dlopen` with
     `RTLD_NOW|RTLD_GLOBAL`).
   - `dl_windows.go` (new) loads DLLs with `LoadLibraryExW` plus
     `LOAD_WITH_ALTERED_SEARCH_PATH`, so an app-local FFmpeg build resolves its
     sibling DLLs without touching `PATH`.
2. `internal/bindings/bindings.go`: `tryOpen` now calls `dl.Open`; `loadLibrary`
   probes the SONAMEs installed on disk first (newest per search path) and only
   then falls back to the fixed version list. Otherwise a stale ABI left next to
   the current one (`ffmpeg4.4`'s `libavutil.so.56` beside FFmpeg 9's `.61`)
   wins merely because its number is still in the hard-coded list.
3. `internal/shim/shim.go`: the optional C shim loads through `dl.Open`.
4. Module path rewritten from `github.com/nonibytes/ffgo` to
   `github.com/team-quaver/ffgo` across all sources.
5. Test data, examples, docs and CI metadata from the release archive are not
   copied; only the packages Liino compiles are kept.
6. `internal/layout` (new): version-aware field offsets for `AVFrame`,
   `AVCodecParameters`, `AVFormatContext` and `AVStream`.
   - Upstream hardcoded one set of offsets "verified on FFmpeg 6.x" and several
     of them were wrong even there (`AVFrame.sample_rate` was read at 216, the
     real 6.x offset is 208; `AVCodecParameters.channels` was read at 148, which
     is not an `AVChannelLayout` offset in any release). On FFmpeg 8 every one of
     those reads lands on a different field, so decoded frames reported
     `rate = 0`, `channels = 0` and `duration = 0`.
   - The tables were measured by compiling `offsetof()` programs against the
     public headers of FFmpeg 5.1.8, 6.1.3, 7.1.1 and 8.1.3 and selecting them at
     runtime from `avutil_version()`. Regenerating them for a new release:
     `gcc -I <ffmpeg-src> off.c && ./a.out` against
     `libavutil/frame.h`, `libavutil/channel_layout.h`,
     `libavcodec/codec_par.h`, `libavformat/avformat.h`, `libavcodec/avcodec.h`.
   - Channel counts additionally fall back to buffer geometry (plane pointers,
     `linesize`, `nb_samples`, `av_get_bytes_per_sample`/
     `av_get_sample_fmt_name`), so a release newer than the last measured table
     degrades instead of feeding garbage to the resampler.
   - `avutil.GetFrameSampleRate`, `GetFrameChannels`, `SetFrameSampleRate`,
     `FrameSetChannels`, `GetFrameKeyFrame` and the `avformat.GetCodecPar*` /
     `GetStream*` / `AVFormatContext` readers now go through `internal/layout`.
   - Not converted: `avcodec`'s `AVCodecContext` field offsets (encoder and
     hardware paths only — Liino decodes, never encodes). They are still measured
     for FFmpeg 6.x and are wrong on 7.x/8.x.
   - The optional C shim (`shim/`, prebuilt) is no longer trusted ahead of the
     tables: it bakes `offsetof()` values in at *its* build time, which says
     nothing about the FFmpeg loaded at *run* time. It stays as a fallback for
     releases without a measured table.
   - AGPL note: this fork stays Apache-2.0, see the license section above.
7. `frame.go`: new `FrameWrapper.SetChannelLayout(channels)` writes the default
   `AVChannelLayout` for a channel count onto a decoder-owned frame. Opus
   mapping family 3 (QQ Music's 7.1.4 tier) decodes 12 planes but leaves
   `AVFrame.ch_layout` unspecified; `swr_convert_frame` then fails on the first
   frame. Liino calls it before resampling so the data can be copied
   channel-faithfully.
8. LoongArch: the build tags now include `loong64` (purego carries the
   dlopen/callback assembly for that ABI), and the Linux library search path
   includes `/usr/lib/loongarch64-linux-gnu` / `/lib/loongarch64-linux-gnu`.
   The optional C shim has no loong64 prebuilt; decoding works without it.

### Why

Upstream ffgo cannot be built for Windows/AMD64 at all: `purego.Dlopen` has no
Windows implementation, so `internal/bindings` fails to compile
(`undefined: purego.Dlopen`). Symbol resolution, by contrast, already works on
Windows because `purego.loadSymbol` maps to `syscall.GetProcAddress`. A module
handle from `LoadLibraryExW` is therefore the only missing piece.

### Removing the fork

Drop this directory and the `replace` once upstream (or a published Team-Quaver
fork) ships a Windows-capable loader, then bump `decode/native` back to the
upstream import path.

## purego-pipewire

- Upstream: <https://github.com/bnema/purego-pipewire> (tag `v0.1.6`).
- License: MIT. The upstream `LICENCE` is kept verbatim.
- Import path: same module path, wired through a `replace` in `go.mod`; only the
  packages Liino compiles are copied.

### Modifications

1. `PlayerConfig` (public and `internal/core`) gained `AppName`, `StreamName`
   and `MediaRole`.
2. `StreamOps.CreatePlaybackStream` takes a `StreamProperties` value.
3. `internal/capi` builds a `spa_dict` and calls `pw_properties_new_dict`, then
   passes it to `pw_stream_new_simple` instead of `nil`. This is what makes the
   OS mixer show **Quaver Music** instead of the host process name
   (`electron`); the daemon otherwise derives `application.name` from
   `pw_get_prgname()` (a Node `process.title` change does not reach it).
4. `PlayerConfig` gained `AdaptiveRate`; when set, `StreamProperties` carries
   the requested rate and `internal/capi` adds `node.rate=1/<rate>` to the
   stream node. Without that property PipeWire keeps the graph at its default
   clock and resamples the stream even when `default.clock.allowed-rates`
   lists the song's rate (mpv requests it the same way).
5. `internal/capi/loop_lock.go`: no longer registers `pw_loop_lock` /
   `pw_loop_unlock`. Those symbols do not exist in libpipewire 1.4.2 (Debian
   13) — calling `purego.RegisterLibFunc` for them panicked during `pw.Init()`
   and killed playback on startup. Stream lifecycle calls now go through
   `pw_loop_invoke(..., block=true)` (available in every supported
   libpipewire), which runs them on the owning main-loop thread. Holding
   `pw_loop_lock` around `pw_stream_set_active` also deadlocked on PipeWire
   1.6 under rapid track switches because the function internally locks its
   data loop.
6. `internal/capi/stream_ops.go`: the `pw_stream_events.process` trampoline is
   allocated once per process and passed per-stream state through the
   `pw_stream_new_simple` user_data pointer. Previously every output session
   called `purego.NewCallback`; callbacks are never freed and purego panics
   after 2000 of them, which consecutive track switches with rate changes
   eventually hit.

### Why

Upstream's player API has no way to set stream properties, and the stream's
node/client therefore kept the default name. There is no runtime workaround
without the stream pointer (which upstream does not expose). Items 5–6 also
fix startup on Debian 13's libpipewire 1.4.2 and consecutive-track-switch hangs
on PipeWire 1.6 (see the comments in `loop_lock.go` and `stream_ops.go`).

### Removing the fork

Drop this directory and the `replace` once upstream (or a published Team-Quaver
fork) exposes stream properties, then construct `pw.PlayerConfig` directly.
