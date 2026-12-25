package virtual

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

func TestVideoStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDriver(t)
		sink := &recordingSink{}
		ctx, cancel := context.WithCancel(t.Context())
		if err := d.Start(ctx, sink); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel() // Start の ctx が終わった後も送出する.
		defer d.Stop()
		time.Sleep(2410 * time.Millisecond)
		synctest.Wait()
		_, frames, names, _ := sink.snapshot()
		if len(frames) != 60 {
			t.Fatalf("映像の送出数が %d です. 期待値は 60 です.", len(frames))
		}
		cameras := d.Cameras()
		if len(cameras) != 1 || cameras[0].Codec != dronev1alpha1.VideoCodec_VIDEO_CODEC_H264 {
			t.Fatal("カメラの情報が正しくありません.")
		}
		for i, au := range frames {
			key := i%10 == 0
			if names[i] != cameras[0].ID || au.Keyframe != key || au.HasParameterSets != key || au.Discontinuity ||
				len(au.Data) == 0 || !bytes.Equal(au.Data, frames[i%30].Data) {
				t.Fatalf("映像の繰り返しが正しくありません: %d", i)
			}
			if i > 0 && time.Duration(au.ReceivedAt-frames[i-1].ReceivedAt) != 40*time.Millisecond {
				t.Fatal("映像の時刻間隔が正しくありません.")
			}
		}
		// 別のフレームのデータと共有していないことも確かめる.
		if &frames[0].Data[0] == &frames[30].Data[0] {
			t.Fatal("繰り返しで映像のバイト列を共有しています.")
		}
	})
}
