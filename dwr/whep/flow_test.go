package whep

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/stream"
)

type mutedVideo struct{ driver.Sink }

func (mutedVideo) VideoAccessUnit(string, driver.AccessUnit) {}
func (m mutedVideo) EndGeneration()                          { m.Sink.(interface{ EndGeneration() }).EndGeneration() }

func controlledVideo(t *testing.T) (*testRig, func(driver.AccessUnit, time.Duration)) {
	t.Helper()
	sinks := make(chan driver.Sink, 1)
	r := setup(t, time.Second, func(s driver.Sink) driver.Sink {
		sinks <- s
		return mutedVideo{s}
	})
	select {
	case s := <-sinks:
		return r, func(au driver.AccessUnit, at time.Duration) {
			au.ReceivedAt = monotime.Time(at)
			s.VideoAccessUnit("front", au)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("試験用の映像配信元が準備されませんでした")
		return nil, nil
	}
}

func waitFor(t *testing.T, condition func() bool, failure string) {
	t.Helper()
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatal(failure)
}

func TestFeedbackResumesAtKeyframe(t *testing.T) {
	r, emit := controlledVideo(t)
	c := newClient(t, webrtc.RTPCodecTypeVideo)
	_, v := r.open(t, c, r.drone.GenerationId, true)
	waitFor(t, func() bool { return v.pc.ConnectionState() == webrtc.PeerConnectionStateConnected }, "視聴セッションがつながりませんでした")
	frames := fixture(t)
	emit(frames[0], time.Second)
	track := c.remoteTrack(t)
	var rx codecs.H264Packet
	first, t0 := receive(t, track, &rx)
	if !bytes.Equal(first, frames[0].Data) {
		t.Fatal("最初のキーフレームが一致しません")
	}
	if err := c.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, v.keyframe.Load, "受信側の PLI が届きませんでした")
	emit(frames[1], time.Second+50*time.Millisecond)
	waitFor(t, func() bool { return !v.keyframe.Load() }, "PLI に応じてキーフレーム待ちに入りませんでした")
	// SPS, PPS を持たない IDR に対し, 購読側が保存したパラメータセットを再度送る.
	idr := frames[0]
	start := []byte{0, 0, 0, 1}
	var want []byte
	for nal := range bytes.SplitSeq(idr.Data, start) {
		if len(nal) == 0 {
			continue
		}
		switch nal[0] & 0x1f {
		case 7, 8:
			want = append(want, start...)
			want = append(want, nal...)
		case 5:
			idr.Data = slices.Concat(start, nal)
		}
	}
	idr.HasParameterSets = false
	want = append(want, idr.Data...)
	emit(idr, time.Second+250*time.Millisecond)
	got, t1 := receive(t, track, &rx)
	if !bytes.Equal(got, want) || t1-t0 != 22500 {
		t.Fatalf("PLI 後は SPS/PPS 付きの IDR と 22500 tick の時刻差が必要です: %d バイト, %d tick", len(got), t1-t0)
	}
	// 機体のリンクで欠落が起きた後は, 欠落したフレームに依存するフレームを読み飛ばす. 欠落マークが付いた IDR にも SPS と PPS が必要.
	damaged := frames[1]
	damaged.Discontinuity = true
	emit(damaged, time.Second+300*time.Millisecond)
	emit(frames[1], time.Second+350*time.Millisecond)
	idr.Discontinuity = true
	emit(idr, time.Second+400*time.Millisecond)
	if got, at := receive(t, track, &rx); !bytes.Equal(got, want) || at-t0 != 36000 {
		t.Fatalf("欠落後に %d バイトを %d tick で受け取りましたが, 36000 tick で SPS/PPS 付きの次の IDR が必要です", len(got), at-t0)
	}
	emit(idr, time.Second+500*time.Millisecond)
	if got, at := receive(t, track, &rx); !bytes.Equal(got, want) || at-t0 != 45000 {
		t.Fatalf("欠落マーク付きの IDR で %d バイトを %d tick で受け取りましたが, 45000 tick で SPS/PPS が必要です", len(got), at-t0)
	}
}

func TestSlowReceiverDoesNotDelayOthers(t *testing.T) {
	r, emit := controlledVideo(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	frames := fixture(t)
	subscribe := func() *stream.Frames {
		t.Helper()
		f, err := r.hub.SubscribeFrames(ctx, r.fleet, r.drone.Id, "front")
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	slow, fast := subscribe(), subscribe()
	enter, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	slowTimes, fastTimes := make(chan uint32, 16), make(chan uint32, 16)
	when := func(times <-chan uint32) uint32 {
		t.Helper()
		select {
		case at := <-times:
			return at
		case <-time.After(4 * time.Second):
			t.Fatal("視聴者にフレームが届きませんでした")
			return 0
		}
	}
	slowDone, fastDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(slowDone)
		first := true
		v := &viewer{ctx: ctx}
		v.sendFrames(slow, func(packet *rtp.Packet) error {
			if packet.Marker {
				slowTimes <- packet.Timestamp
				if first {
					first = false
					close(enter)
					<-release
				}
			}
			return nil
		})
	}()
	go func() {
		defer close(fastDone)
		v := &viewer{ctx: ctx}
		v.sendFrames(fast, func(packet *rtp.Packet) error {
			if packet.Marker {
				fastTimes <- packet.Timestamp
			}
			return nil
		})
	}()
	emit(frames[0], 0)
	startSlow, startFast := when(slowTimes), when(fastTimes)
	<-enter
	for i := range 7 {
		at := time.Duration(i+1) * 40 * time.Millisecond
		emitted := make(chan struct{})
		go func() {
			emit(frames[1], at)
			close(emitted)
		}()
		select {
		case <-emitted:
		case <-time.After(4 * time.Second):
			t.Fatal("遅い視聴者が配信元を待たせました")
		}
		if went := when(fastTimes) - startFast; went != uint32(i+1)*3600 {
			t.Fatalf("速い視聴者の RTP 時刻が不正です: %d", went)
		}
	}
	emit(frames[0], 400*time.Millisecond)
	unblock()
	if went := when(slowTimes) - startSlow; went != 36000 {
		t.Fatalf("遅い視聴者が次のキーフレームから再開しませんでした: %d tick", went)
	}
	if went := when(fastTimes) - startFast; went != 36000 {
		t.Fatalf("フレームの欠落区間を含む RTP 時刻が不正です: %d tick", went)
	}
	cancel()
	for _, done := range []<-chan struct{}{slowDone, fastDone} {
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Fatal("映像待ちの goroutine が止まりませんでした")
		}
	}
}
