package pcm

// Position is where a channel sits in a layout. The zero value means the
// position is unknown.
type Position uint8

// The positions a layout can name. The set covers what the decoders report
// (FFmpeg's AVChannelPosition) and what the output drivers can express
// (PipeWire's spa_audio_channel); the drivers map between their own numbering
// and these names.
const (
	PositionUnknown Position = iota
	PositionNA
	PositionMono
	PositionFrontLeft
	PositionFrontRight
	PositionFrontCenter
	PositionLowFrequency
	PositionSideLeft
	PositionSideRight
	PositionFrontLeftOfCenter
	PositionFrontRightOfCenter
	PositionRearCenter
	PositionRearLeft
	PositionRearRight
	PositionTopCenter
	PositionTopFrontLeft
	PositionTopFrontCenter
	PositionTopFrontRight
	PositionTopRearLeft
	PositionTopRearCenter
	PositionTopRearRight
)

// Layout is the position of every channel of a stream, in the order the
// channels appear in a frame. A nil Layout means the layout is unknown, and
// callers fall back to DefaultLayout for the channel count.
type Layout []Position

// Known reports whether every channel has a position.
func (l Layout) Known() bool {
	if len(l) == 0 {
		return false
	}
	for _, p := range l {
		if p == PositionUnknown {
			return false
		}
	}
	return true
}

// DefaultLayout is FFmpeg's default layout for a channel count
// (av_get_default_channel_layout), which is what the pipeline assumes when a
// decoder reports no layout of its own. Counts it does not cover return nil.
func DefaultLayout(channels int) Layout {
	switch channels {
	case 1:
		return Layout{PositionFrontCenter} // AV_CH_LAYOUT_MONO
	case 2:
		return Layout{PositionFrontLeft, PositionFrontRight}
	case 3:
		return Layout{PositionFrontLeft, PositionFrontRight, PositionLowFrequency} // 2.1
	case 4:
		// AV_CH_LAYOUT_4POINT0: FL FR FC BC.
		return Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionRearCenter}
	case 5:
		// AV_CH_LAYOUT_5POINT0: FL FR FC SL SR.
		return Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionSideLeft, PositionSideRight}
	case 6:
		// AV_CH_LAYOUT_5POINT1: FL FR FC LFE SL SR.
		return Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionLowFrequency,
			PositionSideLeft, PositionSideRight}
	case 7:
		// AV_CH_LAYOUT_6POINT1: FL FR FC LFE BC SL SR.
		return Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionLowFrequency,
			PositionRearCenter, PositionSideLeft, PositionSideRight}
	case 8:
		// AV_CH_LAYOUT_7POINT1: FL FR FC LFE BL BR SL SR (mask bit order).
		return Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionLowFrequency,
			PositionRearLeft, PositionRearRight, PositionSideLeft, PositionSideRight}
	}
	return nil
}

// LayoutFromFFmpeg converts FFmpeg AVChannelPosition values (the AV_CH_* bit
// masks, in data order) into a Layout. It returns nil when any value is one it
// does not know.
func LayoutFromFFmpeg(positions []uint32) Layout {
	if len(positions) == 0 {
		return nil
	}
	out := make(Layout, 0, len(positions))
	for _, p := range positions {
		pos, ok := positionFromFFmpeg(p)
		if !ok {
			return nil
		}
		out = append(out, pos)
	}
	return out
}

func positionFromFFmpeg(p uint32) (Position, bool) {
	switch p {
	case 1 << 0:
		return PositionFrontLeft, true
	case 1 << 1:
		return PositionFrontRight, true
	case 1 << 2:
		return PositionFrontCenter, true
	case 1 << 3:
		return PositionLowFrequency, true
	case 1 << 4:
		return PositionRearLeft, true
	case 1 << 5:
		return PositionRearRight, true
	case 1 << 6:
		return PositionFrontLeftOfCenter, true
	case 1 << 7:
		return PositionFrontRightOfCenter, true
	case 1 << 8:
		return PositionRearCenter, true
	case 1 << 9:
		return PositionSideLeft, true
	case 1 << 10:
		return PositionSideRight, true
	case 1 << 11:
		return PositionTopCenter, true
	case 1 << 12:
		return PositionTopFrontLeft, true
	case 1 << 13:
		return PositionTopFrontCenter, true
	case 1 << 14:
		return PositionTopFrontRight, true
	case 1 << 15:
		return PositionTopRearLeft, true
	case 1 << 16:
		return PositionTopRearCenter, true
	case 1 << 17:
		return PositionTopRearRight, true
	}
	return PositionUnknown, false
}
