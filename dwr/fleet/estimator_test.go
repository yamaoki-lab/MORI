package fleet

import (
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

const (
	initializing = pb.TrackingState_TRACKING_STATE_INITIALIZING
	ready        = pb.TrackingState_TRACKING_STATE_READY
	tracking     = pb.TrackingState_TRACKING_STATE_TRACKING
)

func stateReport(d *pb.Drone, source string, state pb.TrackingState) *pb.EstimatorReport {
	return &pb.EstimatorReport{DroneId: d.Id, Source: source, TrackingState: state, MapRevisionId: "map-1", GenerationId: d.GenerationId}
}

func poseReport(d *pb.Drone, source string, seq uint64) *pb.EstimatorReport {
	r := stateReport(d, source, tracking)
	r.CameraId, r.FrameSeq, r.Confidence = "front", proto.Uint64(seq), proto.Float64(0.5)
	r.CameraPose = &pb.Pose{Position: &pb.Vector3{X: float64(seq)}, Orientation: &pb.Quaternion{W: 1}}
	return r
}

func mustReport(t *testing.T, c *EstimatorConn, r *pb.EstimatorReport) {
	t.Helper()
	if err := c.Report(r); err != nil {
		t.Fatal(err)
	}
}

func samples(t *testing.T, f *Fleet, id string) []EstimatorSample {
	t.Helper()
	out, err := f.EstimatorSamples(id)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// watchOnly は監視を開始してスナップショットを破棄し, それ以降の変更だけが届くようにする.
func watchOnly(t *testing.T, f *Fleet) <-chan *pb.WatchDronesResponse {
	t.Helper()
	events, stop := f.WatchDrones()
	t.Cleanup(stop)
	<-events
	return events
}

func requireEstimators(t *testing.T, events <-chan *pb.WatchDronesResponse, want ...*pb.Estimator) {
	t.Helper()
	if len(events) != 1 {
		t.Fatalf("ウォッチャが %d 件のイベントを受け取りましたが, 期待値は 1 です", len(events))
	}
	got := (<-events).GetDrone()
	if !proto.Equal(&pb.Drone{Estimators: got.GetEstimators()}, &pb.Drone{Estimators: want}) {
		t.Fatalf("estimators は %v でしたが, 期待値は %v です", got.GetEstimators(), want)
	}
}

func TestEstimatorReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		b, _ := createVirtual(t, f, "")
		conn := f.ConnectEstimators()
		defer conn.Close()
		events := watchOnly(t, f)

		mustReport(t, conn, stateReport(a, "slam", initializing))
		slam := &pb.Estimator{Source: "slam", TrackingState: initializing, MapRevisionId: "map-1"}
		requireEstimators(t, events, slam)
		mustReport(t, conn, stateReport(a, "colmap", ready))
		colmap := &pb.Estimator{Source: "colmap", TrackingState: ready, MapRevisionId: "map-1"}
		requireEstimators(t, events, colmap, slam)
		mustReport(t, conn, poseReport(a, "colmap", 1))
		colmap.TrackingState = tracking
		requireEstimators(t, events, colmap, slam)

		time.Sleep(time.Second)
		before := monotime.Now()
		report := poseReport(a, "colmap", 2)
		mustReport(t, conn, report)
		if len(events) != 0 {
			t.Fatalf("新しい姿勢がウォッチャに届きました: %v", <-events)
		}
		sent := proto.CloneOf(report)
		report.CameraPose.Position.X = 100
		got := samples(t, f, a.Id)
		if len(got) != 2 || got[0].Received != before || !proto.Equal(got[0].Report, sent) || got[1].Report.Source != "slam" {
			t.Fatalf("最新のレポートは %v です", got)
		}
		if got[1].Received != before-monotime.Time(time.Second) {
			t.Fatalf("別の推定器のレポートによってこの推定器の時刻が変わりました: %v", got[1].Received)
		}
		got[0].Report.CameraPose.Position.X = 100
		if !proto.Equal(samples(t, f, a.Id)[0].Report, sent) {
			t.Fatal("返されたレポートへの変更によって保存済みのレポートが変わりました")
		}

		moved := poseReport(a, "colmap", 3)
		moved.MapRevisionId = "map-2"
		mustReport(t, conn, moved)
		colmap.MapRevisionId = "map-2"
		requireEstimators(t, events, colmap, slam)
		named := proto.CloneOf(moved)
		named.DisplayName = "地図との照合"
		mustReport(t, conn, named)
		colmap.DisplayName = "地図との照合"
		requireEstimators(t, events, colmap, slam)
		if n := len(samples(t, f, b.Id)); n != 0 {
			t.Fatalf("もう一方のドローンに推定器が %d 個あります", n)
		}
	})
}

func TestEstimatorConnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		b, _ := createVirtual(t, f, "")
		old, other := f.ConnectEstimators(), f.ConnectEstimators()
		mustReport(t, old, stateReport(a, "colmap", ready))
		mustReport(t, old, stateReport(a, "slam", ready))
		mustReport(t, old, stateReport(b, "colmap", ready))
		// 推定器は, 古い接続が切れたことに dwr が気付く前に再接続する.
		mustReport(t, other, stateReport(a, "colmap", ready))
		events := watchOnly(t, f)
		old.Close()
		if len(events) != 2 {
			t.Fatalf("ウォッチャが %d 件のイベントを受け取りましたが, 期待値は各ドローンにつき 1 件です", len(events))
		}
		if list := get(t, f, a.Id).Estimators; len(list) != 1 || list[0].Source != "colmap" {
			t.Fatalf("1 台目のドローンの estimators は %v です", list)
		}
		if list := get(t, f, b.Id).Estimators; len(list) != 0 || len(samples(t, f, b.Id)) != 0 {
			t.Fatalf("2 台目のドローンの estimators は %v です", list)
		}
		if err := old.Report(stateReport(a, "slam", ready)); !errors.Is(err, ErrClosed) {
			t.Fatalf("Close 後のレポートが %v を返しました", err)
		}
		old.Close()
		if len(samples(t, f, a.Id)) != 1 || len(events) != 2 {
			t.Fatal("2 回目の Close によって estimators が変わりました")
		}
	})
}

func TestEstimatorGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		conn := f.ConnectEstimators()
		mustReport(t, conn, poseReport(a, "colmap", 500))
		cfg := virtualConfig()
		cfg.GetVirtual().TelemetryInterval = durationpb.New(20 * time.Millisecond)
		updated, err := f.UpdateDroneConfig(a.Id, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(updated.Estimators) != 0 || len(samples(t, f, a.Id)) != 0 {
			t.Fatalf("新しい世代が推定器を持った状態で開始されました: %v", updated.Estimators)
		}
		if err := conn.Report(poseReport(a, "colmap", 501)); !errors.Is(err, ErrOldGeneration) {
			t.Fatalf("古い世代のレポートが %v を返しました", err)
		}
		if n := len(samples(t, f, a.Id)); n != 0 {
			t.Fatalf("拒否されたレポートによって推定器が %d 個追加されました", n)
		}
		mustReport(t, conn, poseReport(updated, "colmap", 0))
		if err := f.DeleteDrone(a.Id); err != nil {
			t.Fatal(err)
		}
		if err := conn.Report(poseReport(updated, "colmap", 1)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("削除されたドローンに対するレポートが %v を返しました", err)
		}
		conn.Close()
	})
}

func TestInvalidReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		conn := f.ConnectEstimators()
		mustReport(t, conn, poseReport(a, "colmap", 1))
		for name, change := range map[string]func(*pb.EstimatorReport){
			"source なし":         func(r *pb.EstimatorReport) { r.Source = "" },
			"source にスラッシュ":     func(r *pb.EstimatorReport) { r.Source = "a/b" },
			"状態なし":              func(r *pb.EstimatorReport) { r.TrackingState = 0 },
			"未知の状態":             func(r *pb.EstimatorReport) { r.TrackingState = 99 },
			"負の confidence":     func(r *pb.EstimatorReport) { r.Confidence = proto.Float64(-0.1) },
			"大きすぎる confidence":  func(r *pb.EstimatorReport) { r.Confidence = proto.Float64(1.1) },
			"NaN の confidence":  func(r *pb.EstimatorReport) { r.Confidence = proto.Float64(math.NaN()) },
			"position なし":       func(r *pb.EstimatorReport) { r.CameraPose.Position = nil },
			"orientation なし":    func(r *pb.EstimatorReport) { r.CameraPose.Orientation = nil },
			"NaN の x":           func(r *pb.EstimatorReport) { r.CameraPose.Position.X = math.NaN() },
			"無限大の y":            func(r *pb.EstimatorReport) { r.CameraPose.Position.Y = math.Inf(-1) },
			"NaN の z":           func(r *pb.EstimatorReport) { r.CameraPose.Position.Z = math.NaN() },
			"ゼロの orientation":   func(r *pb.EstimatorReport) { r.CameraPose.Orientation.W = 0 },
			"長すぎる orientation":  func(r *pb.EstimatorReport) { r.CameraPose.Orientation.X = 0.5 },
			"NaN の orientation": func(r *pb.EstimatorReport) { r.CameraPose.Orientation.Y = math.NaN() },
			"未知のカメラ":            func(r *pb.EstimatorReport) { r.CameraId = "rear" },
			"カメラなしの姿勢":          func(r *pb.EstimatorReport) { r.CameraId, r.FrameSeq = "", nil },
			"カメラなしの seq":        func(r *pb.EstimatorReport) { r.CameraId, r.CameraPose = "", nil },
		} {
			r := poseReport(a, "colmap", 2)
			change(r)
			if err := conn.Report(r); !errors.Is(err, ErrInvalidReport) {
				t.Errorf("%s: Report が %v を返しました", name, err)
			}
		}
		if got := samples(t, f, a.Id); len(got) != 1 || got[0].Report.GetFrameSeq() != 1 {
			t.Fatalf("無効なレポートが最新のレポートを置き換えました: %v", got)
		}
		rounded := poseReport(a, "colmap", 2)
		rounded.CameraPose.Orientation = &pb.Quaternion{Y: 0.707, W: 0.707}
		mustReport(t, conn, rounded)
	})
}

func TestPreloadMap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New(Options{})
		defer f.Close()
		a, _ := createVirtual(t, f, "")
		events := watchOnly(t, f)
		if err := f.PreloadMap(a.Id, ""); !errors.Is(err, ErrInvalidMap) {
			t.Fatalf("空の revision が %v を返しました", err)
		}
		if err := f.PreloadMap("virtual-9", "map-1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("未知のドローンが %v を返しました", err)
		}
		if err := f.PreloadMap(a.Id, "map-1"); err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 {
			t.Fatalf("ウォッチャが %d 件のイベントを受け取りましたが, 期待値は 1 です", len(events))
		}
		if got := (<-events).GetDrone().GetMapRevisionId(); got != "map-1" {
			t.Fatalf("ウォッチャがマップ %q を受け取りました", got)
		}
		if err := f.PreloadMap(a.Id, "map-1"); err != nil || len(events) != 0 {
			t.Fatalf("同じマップが %v を返し, %d 件のイベントを送りました", err, len(events))
		}
		cfg := virtualConfig()
		cfg.GetVirtual().TelemetryInterval = durationpb.New(20 * time.Millisecond)
		updated, err := f.UpdateDroneConfig(a.Id, cfg)
		if err != nil || updated.MapRevisionId != "map-1" {
			t.Fatalf("新しい設定が %v, %v を返しました", updated, err)
		}
		synctest.Wait()
		launch(t, f, a.Id, allow)
		if err := f.PreloadMap(a.Id, "map-2"); !errors.Is(err, ErrFlight) {
			t.Fatalf("飛行中の別のマップが %v を返しました", err)
		}
		if err := f.PreloadMap(a.Id, "map-1"); err != nil {
			t.Fatalf("飛行中の同じマップが %v を返しました", err)
		}
		if got := get(t, f, a.Id).MapRevisionId; got != "map-1" {
			t.Fatalf("飛行中のマップは %q です", got)
		}
	})
}
