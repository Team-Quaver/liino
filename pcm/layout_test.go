package pcm

import "testing"

// TestDefaultLayoutMatchesFFmpeg 守住默认布局与 FFmpeg 的
// av_get_default_channel_layout 一致：管线在解码器不报布局时按它假设声道顺序，
// 错了就会把声道接到错误的位置上。
func TestDefaultLayoutMatchesFFmpeg(t *testing.T) {
	cases := []struct {
		channels int
		want     Layout
	}{
		{1, Layout{PositionFrontCenter}},
		{2, Layout{PositionFrontLeft, PositionFrontRight}},
		{3, Layout{PositionFrontLeft, PositionFrontRight, PositionLowFrequency}},
		{4, Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionRearCenter}},
		{5, Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionSideLeft, PositionSideRight}},
		{6, Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionLowFrequency, PositionSideLeft, PositionSideRight}},
		{7, Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionLowFrequency, PositionRearCenter, PositionSideLeft, PositionSideRight}},
		{8, Layout{PositionFrontLeft, PositionFrontRight, PositionFrontCenter, PositionLowFrequency, PositionRearLeft, PositionRearRight, PositionSideLeft, PositionSideRight}},
	}
	for _, c := range cases {
		got := DefaultLayout(c.channels)
		if len(got) != len(c.want) {
			t.Fatalf("%d 声道：默认布局 %v，期望 %v", c.channels, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%d 声道：默认布局 %v，期望 %v", c.channels, got, c.want)
			}
		}
	}
	if got := DefaultLayout(12); got != nil {
		t.Fatalf("12 声道不该有默认布局，实得 %v", got)
	}
}

// TestLayoutFromFFmpeg 守住 FFmpeg 声道位置（AV_CH_* 位掩码）到布局的映射，
// 以及不认识的取值整条作废——半个猜出来的布局比没有布局更糟。
func TestLayoutFromFFmpeg(t *testing.T) {
	quad := LayoutFromFFmpeg([]uint32{1 << 0, 1 << 1, 1 << 4, 1 << 5})
	want := Layout{PositionFrontLeft, PositionFrontRight, PositionRearLeft, PositionRearRight}
	if len(quad) != len(want) {
		t.Fatalf("quad 布局 %v，期望 %v", quad, want)
	}
	for i := range quad {
		if quad[i] != want[i] {
			t.Fatalf("quad 布局 %v，期望 %v", quad, want)
		}
	}
	if !quad.Known() {
		t.Fatal("quad 布局应当是已知布局")
	}
	if got := LayoutFromFFmpeg([]uint32{1 << 0, 1 << 25}); got != nil {
		t.Fatalf("不认识的声道位置应整条作废，实得 %v", got)
	}
	if got := LayoutFromFFmpeg(nil); got != nil {
		t.Fatalf("空位置列表应得 nil，实得 %v", got)
	}
	if (Layout{PositionFrontLeft, PositionUnknown}).Known() {
		t.Fatal("含未知位置的布局不该算已知")
	}
}
