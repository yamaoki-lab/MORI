package stream

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

var (
	testSPS = []byte{0, 0, 0, 1, 0x67, 0x11}
	testPPS = []byte{0, 0, 0, 1, 0x68, 0x22}
	testIDR = []byte{0, 0, 0, 1, 0x65, 0x33}
	testP   = []byte{0, 0, 0, 1, 0x41, 0x44}
)

func TestFramesJoinAndRecover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := New()
		f, ready := controlledFleet(t, h)
		defer f.Close()
		defer h.Close()
		d := createDrone(t, f, time.Second)
		sink := <-ready
		camera := d.Cameras[0].Id
		put := func(stamp int64, data []byte, key, sets, gap bool) {
			sink.VideoAccessUnit(camera, driver.AccessUnit{Data: data, ReceivedAt: monotime.Time(stamp), Keyframe: key, HasParameterSets: sets, Discontinuity: gap})
		}
		full := bytes.Join([][]byte{testSPS, testPPS, testIDR}, nil)
		// 開始コードが 3 バイトと 4 バイトの場合を同じストリームで扱う.
		put(11, bytes.Join([][]byte{testSPS[1:], testPPS, testIDR}, nil), true, true, false)
		if _, err := h.SubscribeFrames(ctx, f, d.Id, "unknown"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("未知のカメラを購読できました: %v", err)
		}
		slow, err := h.SubscribeFrames(ctx, f, d.Id, camera)
		if err != nil || slow.GenerationID() != d.GenerationId {
			t.Fatalf("映像の購読を開始できませんでした: %v", err)
		}
		fast, err := h.SubscribeFrames(ctx, f, d.Id, camera)
		if err != nil {
			t.Fatal(err)
		}
		put(12, testP, false, false, false)
		put(13, testIDR, true, false, false)
		for _, sub := range []*Frames{slow, fast} {
			first, err := sub.Next(ctx)
			if err != nil || first.FrameSeq != 3 || first.ReceiveMonoNs != 13 || !first.Keyframe ||
				!first.HasParameterSets || first.Discontinuity || !bytes.Equal(first.Data, full) {
				t.Fatalf("次の IDR を SPS と PPS 付きで受け取れませんでした: %v, %v", first, err)
			}
		}
		for i := range frameCapacity + 2 {
			stamp := int64(i) + 14
			put(stamp, testP, false, false, i == 0)
			next, err := fast.Next(ctx)
			if err != nil || next.FrameSeq != uint64(stamp-10) || next.Discontinuity != (i == 0) || !bytes.Equal(next.Data, testP) {
				t.Fatalf("遅い購読者を待たずに, 元の欠落フラグ付きで受信できませんでした: %v, %v", next, err)
			}
		}
		other := "secondary"
		sink.VideoAccessUnit(other, driver.AccessUnit{Data: testIDR, Keyframe: true})
		if c := sink.cameras[other]; c.sequence != 1 || c.sps != nil || c.pps != nil {
			t.Fatal("採番またはパラメータセットがカメラ間で共有されています")
		}
		put(20, full, true, true, false)
		resumed, err := slow.Next(ctx)
		if err != nil || resumed.FrameSeq != 10 || !resumed.Keyframe || !resumed.Discontinuity || !bytes.Equal(resumed.Data, full) {
			t.Fatalf("番号が飛び, 欠落フラグが付いた IDR から再開できませんでした: %v, %v", resumed, err)
		}
		put(21, testP, false, false, false)
		after, err := slow.Next(ctx)
		if err != nil || after.FrameSeq != 11 || after.Discontinuity {
			t.Fatalf("再開後に欠落フラグが残っています: %v, %v", after, err)
		}
	})
}

func TestFramesWaitForDecodableKeyframe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := New()
		f, ready := controlledFleet(t, h)
		defer f.Close()
		defer h.Close()
		d := createDrone(t, f, time.Second)
		sub, err := h.SubscribeFrames(ctx, f, d.Id, d.Cameras[0].Id)
		if err != nil {
			t.Fatal(err)
		}
		sink := <-ready
		// PPS のない SPS だけでは復号を開始できない.
		sink.VideoAccessUnit(sub.cameraID, driver.AccessUnit{Data: append(bytes.Clone(testSPS), testP...)})
		sink.VideoAccessUnit(sub.cameraID, driver.AccessUnit{Data: testIDR, Keyframe: true})
		short, cancel := context.WithTimeout(ctx, time.Millisecond)
		defer cancel()
		if frame, err := sub.Next(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("パラメータセットのない IDR を受理しました: %v, %v", frame, err)
		}
		full := bytes.Join([][]byte{testSPS, testPPS, testIDR}, nil)
		sink.VideoAccessUnit(sub.cameraID, driver.AccessUnit{Data: full, Keyframe: true, HasParameterSets: true})
		frame, err := sub.Next(ctx)
		if err != nil || frame.FrameSeq != 3 || !bytes.Equal(frame.Data, full) {
			t.Fatalf("パラメータセットを含む IDR が届きませんでした: %v, %v", frame, err)
		}
		if err := f.DeleteDrone(d.Id); err != nil {
			t.Fatal(err)
		}
		sink.VideoAccessUnit(sub.cameraID, driver.AccessUnit{Data: full, Keyframe: true, HasParameterSets: true})
		if sink.cameras != nil {
			t.Fatal("終了した世代が映像を保持しています")
		}
	})
}

func TestFramesOverrunBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := New()
		f, ready := controlledFleet(t, h)
		defer f.Close()
		defer h.Close()
		d := createDrone(t, f, time.Second)
		sub, err := h.SubscribeFrames(ctx, f, d.Id, d.Cameras[0].Id)
		if err != nil {
			t.Fatal(err)
		}
		sink := <-ready
		key := driver.AccessUnit{Data: bytes.Join([][]byte{testSPS, testPPS, testIDR}, nil), Keyframe: true, HasParameterSets: true}
		put := func(units ...driver.AccessUnit) {
			for _, au := range units {
				sink.VideoAccessUnit(sub.cameraID, au)
			}
		}
		expect := func(seq uint64, gap bool) {
			t.Helper()
			frame, err := sub.Next(ctx)
			if err != nil || frame.FrameSeq != seq || frame.Discontinuity != gap {
				t.Fatalf("フレーム %d (欠落 %t) を受け取れませんでした: %v, %v", seq, gap, frame, err)
			}
		}
		p := driver.AccessUnit{Data: testP}
		put(key)
		expect(1, false)
		// ちょうどリング 1 周分の遅れであれば, フレームは失われない.
		put(p, p, p, p)
		expect(2, false)
		// さらに 1 フレーム遅れるとフレーム 3 が破棄され, リング内に残っているキーフレームから読み取りを再開する.
		put(key, p)
		expect(6, true)
		expect(7, false)
	})
}
