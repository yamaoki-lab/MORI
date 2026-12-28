package stream

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/fleet"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

func virtualConfig(interval time.Duration) *pb.DroneConfig {
	return &pb.DroneConfig{Driver: &pb.DroneConfig_Virtual{Virtual: &pb.VirtualConfig{
		TelemetryInterval: durationpb.New(interval),
		VideoInterval:     durationpb.New(interval),
	}}}
}

// gatedSink は, 実際の仮想機の周期出力を使わず, テストが決めた順でサンプルを流す.
type gatedSink struct{ *source }

func (gatedSink) Telemetry(*pb.RawTelemetry)                {}
func (gatedSink) VideoAccessUnit(string, driver.AccessUnit) {}

func controlledFleet(t *testing.T, h *Hub) (*fleet.Fleet, <-chan *source) {
	t.Helper()
	ready := make(chan *source, 8)
	f := fleet.New(fleet.Options{Prefix: "/test/prefix/dwr", SinkFor: func(id, generation string) driver.Sink {
		s := h.SinkFor(id, generation).(*source)
		ready <- s
		return gatedSink{s}
	}})
	return f, ready
}

func createDrone(t *testing.T, f *fleet.Fleet, interval time.Duration) *pb.Drone {
	t.Helper()
	d, err := f.CreateDrone(virtualConfig(interval), "")
	if err != nil {
		t.Fatalf("仮想機を作成できませんでした: %v", err)
	}
	return d
}

func rawSample(at int64) *pb.RawTelemetry {
	return telemetry.Raw(telemetry.FormatDWR, monotime.Time(at), nil)
}

func TestTelemetryLatestAndLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := New()
		f, ready := controlledFleet(t, h)
		defer f.Close()
		defer h.Close()
		d := createDrone(t, f, time.Second)
		sub, err := h.SubscribeTelemetry(ctx, f, d.Id)
		if err != nil || sub.GenerationID() != d.GenerationId {
			t.Fatalf("現在の世代の購読を開始できませんでした: %v", err)
		}
		sink := <-ready
		for i := int64(1); i <= 3; i++ {
			sink.Telemetry(rawSample(i))
		}
		sample, err := sub.Next(ctx)
		if err != nil || sample.GetReceiveMonoNs() != 3 {
			t.Fatalf("最新のサンプルを受け取れませんでした: %v, %v", sample, err)
		}
		cancelled, cancel := context.WithCancel(ctx)
		waiting := make(chan error, 1)
		go func() {
			_, err := sub.Next(cancelled)
			waiting <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-waiting; !errors.Is(err, context.Canceled) {
			t.Fatalf("購読の待機をキャンセルできませんでした: %v", err)
		}
		sink.Telemetry(rawSample(4))
		if _, err := sub.Next(cancelled); !errors.Is(err, context.Canceled) {
			t.Fatalf("キャンセル後にサンプルを受け取りました: %v", err)
		}
		if err := f.DeleteDrone(d.Id); err != nil {
			t.Fatal(err)
		}
		if _, err := sub.Next(ctx); !errors.Is(err, ErrClosed) {
			t.Fatalf("削除した世代の保留中の値が捨てられませんでした: %v", err)
		}
		h.mu.Lock()
		retained := h.sources[d.GenerationId]
		h.mu.Unlock()
		if retained != nil {
			t.Fatal("削除した世代の配信元が残っています")
		}
		sink.Telemetry(rawSample(5))
		if sink.latest != nil {
			t.Fatal("終了した世代がサンプルを保持しています")
		}
		other := createDrone(t, f, time.Second)
		otherSub, err := h.SubscribeTelemetry(ctx, f, other.Id)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := otherSub.Next(ctx)
			waiting <- err
		}()
		synctest.Wait()
		h.Close()
		if err := <-waiting; !errors.Is(err, ErrClosed) {
			t.Fatalf("Close が待機中の購読を終了しませんでした: %v", err)
		}
		if _, err := h.SubscribeTelemetry(ctx, f, other.Id); !errors.Is(err, ErrClosed) {
			t.Fatalf("停止後に購読を作成しました: %v", err)
		}
		late := h.SinkFor(other.Id, "late").(*source)
		late.Telemetry(rawSample(6))
		if late.latest != nil {
			t.Fatal("停止後に作った配信元がサンプルを保持しています")
		}
	})
}

func TestSubscribeBeforeSinkReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New()
		defer h.Close()
		release := make(chan struct{})
		f := fleet.New(fleet.Options{SinkFor: func(id, generation string) driver.Sink {
			<-release
			return h.SinkFor(id, generation)
		}})
		defer f.Close()
		d := createDrone(t, f, time.Second)
		short, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := h.SubscribeTelemetry(short, f, d.Id); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("配信元の準備を待つ間に期限切れで終了しませんでした: %v", err)
		}
		waiting := make(chan error, 1)
		go func() {
			_, err := h.SubscribeTelemetry(context.Background(), f, d.Id)
			waiting <- err
		}()
		synctest.Wait()
		go f.DeleteDrone(d.Id)
		// ドライバが停止するまで機体はまだ存在しているため, ErrNotFound にはならない.
		if err := <-waiting; !errors.Is(err, fleet.ErrBusy) {
			t.Fatalf("世代の終了中の購読が ErrBusy になりませんでした: %v", err)
		}
		close(release)
		synctest.Wait()
		if _, err := h.SubscribeTelemetry(context.Background(), f, d.Id); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("削除した機体の購読が ErrNotFound になりませんでした: %v", err)
		}
	})
}
