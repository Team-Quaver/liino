package liino

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/team-quaver/liino/decode"
	"github.com/team-quaver/liino/output"
	"github.com/team-quaver/liino/pcm"
)

// gatedSwitchDriver blocks the first device open, then fails it; later opens
// succeed via the null sink. It models a slow OS audio session that a user
// skips past before it finishes opening.
type gatedSwitchDriver struct {
	gate  chan struct{}
	mu    sync.Mutex
	opens int
}

func (d *gatedSwitchDriver) Name() string          { return "test-gated-switch" }
func (d *gatedSwitchDriver) Priority() int         { return -1 }
func (d *gatedSwitchDriver) Probe() (bool, string) { return true, "gated switch test driver" }
func (d *gatedSwitchDriver) Devices() ([]output.Device, error) {
	return []output.Device{{ID: "gated", Driver: d.Name(), Name: "Gated", Default: true, Formats: []pcm.Format{pcm.DefaultFormat()}}}, nil
}
func (d *gatedSwitchDriver) Open(opts output.Options) (output.Output, error) {
	d.mu.Lock()
	d.opens++
	n := d.opens
	d.mu.Unlock()
	if n == 1 {
		<-d.gate
		return nil, errors.New("slow output session failed")
	}
	driver, ok := output.Lookup("null")
	if !ok {
		return nil, errors.New("null driver missing")
	}
	return driver.Open(opts)
}

func (d *gatedSwitchDriver) openCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.opens
}

// 连续切歌时，旧曲目的异步开工不能把新曲目判死：慢速 Open 在切歌后才失败，
// 旧实现会把错误 fail 到新曲目上（StateFailed + KindFailed），播放器随之
// 卡在加载/反复降档。这条测试守住「旧代次失败只丢弃、不污染新代次」。
func TestTrackSwitchDuringSlowOutputStartKeepsNewTrack(t *testing.T) {
	registerFake(t, &fakeBackend{})
	gated := &gatedSwitchDriver{gate: make(chan struct{})}
	output.Register(gated)
	t.Cleanup(func() { output.Unregister(gated.Name()) })

	p, err := New(testConfig("fake"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	events, cancel := p.Events(256)
	defer cancel()

	p.mu.Lock()
	p.cfg.Driver = gated.Name()
	p.mu.Unlock()

	if err := p.Open(context.Background(), decode.Source{URI: "fake://first"}, OpenOptions{AutoPlay: true}); err != nil {
		t.Fatal(err)
	}
	// evaluate flips to Playing before the async device start claims the gate.
	waitForGatedOpen(t, gated)

	if err := p.Open(context.Background(), decode.Source{URI: "fake://second"}, OpenOptions{AutoPlay: true}); err != nil {
		t.Fatal(err)
	}
	// Let the new load reach evaluate before releasing the old slow open.
	waitForSnapshotState(t, p, StatePlaying, 3*time.Second)
	close(gated.gate)

	deadline := time.Now().Add(3 * time.Second)
	for {
		if got := p.Snapshot().State; got == StatePlaying {
			before := p.pulled.Load()
			time.Sleep(120 * time.Millisecond)
			if p.pulled.Load() <= before {
				t.Fatalf("new track did not reach the device: state=%s pulled=%d", p.Snapshot().State, p.pulled.Load())
			}
			break
		} else if got == StateFailed || got == StateStopped || got == StateClosed {
			t.Fatalf("slow old output start poisoned the new track: state=%s err=%q", got, p.Snapshot().Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("new track stuck at state=%s", p.Snapshot().State)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if gated.openCount() < 2 {
		t.Fatalf("driver opens = %d, want the new load to retry its own output", gated.openCount())
	}
	for {
		select {
		case ev := <-events:
			if ev.Kind == KindFailed {
				t.Fatalf("stale output start failed the new track: %s", ev.Err)
			}
		case <-time.After(50 * time.Millisecond):
			return
		}
	}
}

func waitForSnapshotState(t *testing.T, p *Player, want State, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if got := p.Snapshot().State; got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for state %s, last=%+v", want, p.Snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitForGatedOpen(t *testing.T, d *gatedSwitchDriver) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if d.openCount() > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("old load never reached the slow device open")
}

// 连续切歌（含自适应采样率切换）后，最后一条曲目必须仍然能起播并推进时钟。
func TestRapidTrackSwitchesKeepPlaying(t *testing.T) {
	fake := &fakeBackend{rates: []int{44100, 48000, 96000}}
	registerFake(t, fake)
	cfg := testConfig("fake")
	cfg.AdaptiveRate = true
	cfg.SwitchDeviceRate = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	events, cancel := p.Events(512)
	defer cancel()

	for i := 0; i < 18; i++ {
		if err := p.Open(context.Background(), decode.Source{URI: "fake://track"}, OpenOptions{AutoPlay: true}); err != nil {
			t.Fatal(err)
		}
		switch i % 3 {
		case 0:
			time.Sleep(time.Millisecond)
		case 1:
			time.Sleep(25 * time.Millisecond)
		default:
			time.Sleep(70 * time.Millisecond)
		}
	}
	waitState(t, p, events, StatePlaying, 3*time.Second)
	before := p.pulled.Load()
	time.Sleep(120 * time.Millisecond)
	if p.pulled.Load() <= before {
		t.Fatalf("after rapid switching the device is idle: state=%s pulled %d->%d", p.Snapshot().State, before, p.pulled.Load())
	}
}
