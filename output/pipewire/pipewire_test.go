package pipewire

import (
	"testing"

	"github.com/team-quaver/liino/pcm"
)

// TestSpaPositions 守住 pcm 布局到 PipeWire 声道图（enum spa_audio_channel）的
// 映射，以及「描述不了就不给」：无 position 的流会被 PipeWire 的 channelmixer
// 丢掉前两个声道以外的一切（4 声道 Ogg 只剩前两声道）。
func TestSpaPositions(t *testing.T) {
	quad := pcm.Layout{pcm.PositionFrontLeft, pcm.PositionFrontRight, pcm.PositionRearLeft, pcm.PositionRearRight}
	got := spaPositions(quad, 4)
	want := []uint32{3, 4, 12, 13} // FL FR RL RR
	if len(got) != len(want) {
		t.Fatalf("quad 声道图 %v，期望 %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("quad 声道图 %v，期望 %v", got, want)
		}
	}

	surround := pcm.Layout{pcm.PositionFrontLeft, pcm.PositionFrontRight, pcm.PositionFrontCenter,
		pcm.PositionLowFrequency, pcm.PositionSideLeft, pcm.PositionSideRight}
	got = spaPositions(surround, 6)
	want = []uint32{3, 4, 5, 6, 7, 8} // FL FR FC LFE SL SR
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("5.1 声道图 %v，期望 %v", got, want)
		}
	}

	if got := spaPositions(nil, 4); got != nil {
		t.Fatalf("没有布局时不该给声道图，实得 %v", got)
	}
	if got := spaPositions(quad, 2); got != nil {
		t.Fatalf("布局与声道数不符时不该给声道图，实得 %v", got)
	}
	if got := spaPositions(pcm.Layout{pcm.PositionFrontLeft, pcm.PositionUnknown}, 2); got != nil {
		t.Fatalf("含未知位置的布局不该给声道图，实得 %v", got)
	}
}
