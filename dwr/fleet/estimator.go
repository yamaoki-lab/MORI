package fleet

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"

	"google.golang.org/protobuf/proto"

	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

var (
	// ErrInvalidReport は欠けているフィールドまたは無効なフィールドがある推定器のレポートに対するエラーである.
	ErrInvalidReport = errors.New("fleet: 推定器のレポートが無効です")
	// ErrOldGeneration はドローンの別の世代のフレームに関する推定器のレポートに対するエラーである.
	ErrOldGeneration = errors.New("fleet: 推定器のレポートはドローンの現在の世代のものではありません")
	// ErrInvalidMap は空のマップの revision に対するエラーである.
	ErrInvalidMap = errors.New("fleet: マップの revision が空です")
)

// sourcePattern は source をトピックパスの 1 セグメントになれる文字に制限する.
var sourcePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// EstimatorConn は推定器のレポートを運ぶ 1 本の接続であり, 例えば 1 本の WebSocket である.
// 複数の推定器と複数のドローンを運べる. そのメソッドは並行して呼び出せる.
type EstimatorConn struct {
	fleet  *Fleet
	closed bool // fleet.mu で保護される.
}

// EstimatorSample は 1 つの推定器の最新のレポートである.
type EstimatorSample struct {
	Report *pb.EstimatorReport
	// Received は dwr がレポートを受信した時刻である. 推定器は接続を閉じずに停止することがあるため,
	// サンプルを使って飛行する前にその経過時間を確認すること.
	Received monotime.Time
}

// estimator はドローンの 1 つの推定器である. conn はその最新のレポートを送った接続である.
type estimator struct {
	conn   *EstimatorConn
	sample EstimatorSample
}

// ConnectEstimators は推定器の接続を開始する. 呼び出し元はこれを閉じる必要がある.
func (f *Fleet) ConnectEstimators() *EstimatorConn { return &EstimatorConn{fleet: f} }

// Report はレポートをその推定器の最新のレポートとして保存する.
// ウォッチャは姿勢のたびではなく, Drone.estimators が変わったときにのみこれを知る.
// Close 後は ErrClosed を返す.
func (c *EstimatorConn) Report(report *pb.EstimatorReport) error {
	report = proto.CloneOf(report)
	if err := checkReport(report); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidReport, err)
	}
	f := c.fleet
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	e, err := f.lookup(report.DroneId)
	if err != nil {
		return err
	}
	if report.GenerationId != e.state.GenerationId {
		return ErrOldGeneration
	}
	if !e.hasCameraOf(report) {
		return fmt.Errorf("%w: ドローンにカメラ %q がありません", ErrInvalidReport, report.CameraId)
	}
	latest := estimator{conn: c, sample: EstimatorSample{Report: report, Received: monotime.Now()}}
	i, found := slices.BinarySearchFunc(e.estimators, report.Source, func(x estimator, source string) int {
		return cmp.Compare(x.sample.Report.Source, source)
	})
	if found {
		e.estimators[i] = latest
	} else {
		e.estimators = slices.Insert(e.estimators, i, latest)
	}
	e.updateEstimators()
	return nil
}

// Close は最新のレポートがこの接続経由で届いた推定器を削除する.
// すでに新しい接続経由でレポートを送った推定器は残る.
func (c *EstimatorConn) Close() {
	f := c.fleet
	f.mu.Lock()
	defer f.mu.Unlock()
	c.closed = true
	for _, e := range f.entries {
		e.estimators = slices.DeleteFunc(e.estimators, func(x estimator) bool { return x.conn == c })
		e.updateEstimators()
	}
}

// EstimatorSamples はドローンの各推定器の最新のレポートを source 順に並べて返す.
func (f *Fleet) EstimatorSamples(id string) ([]EstimatorSample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return nil, err
	}
	out := make([]EstimatorSample, len(e.estimators))
	for i, x := range e.estimators {
		out[i] = EstimatorSample{Report: proto.CloneOf(x.sample.Report), Received: x.sample.Received}
	}
	return out, nil
}

// PreloadMap はドローンの推定器に読み込むマップを伝える. 読み込み完了は待たない.
// 推定器はマップの読み込み中に姿勢を持たないため, 別のマップを受け入れるのは地上にいるドローンだけである.
func (f *Fleet) PreloadMap(id, mapRevisionID string) error {
	if mapRevisionID == "" {
		return ErrInvalidMap
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return err
	}
	if e.state.MapRevisionId == mapRevisionID {
		return nil
	}
	if e.state.FlightState != grounded {
		return ErrFlight
	}
	e.state.MapRevisionId = mapRevisionID
	f.changed(e)
	return nil
}

// updateEstimators は Drone.estimators を再構築し, 変化があればウォッチャに伝える. fleet.mu を保持した状態で呼び出すこと.
func (e *aircraft) updateEstimators() {
	var list []*pb.Estimator
	for _, x := range e.estimators {
		r := x.sample.Report
		list = append(list, &pb.Estimator{Source: r.Source, TrackingState: r.TrackingState, MapRevisionId: r.MapRevisionId, DisplayName: r.DisplayName})
	}
	if slices.EqualFunc(list, e.state.Estimators, func(a, b *pb.Estimator) bool { return proto.Equal(a, b) }) {
		return
	}
	e.state.Estimators = list
	e.fleet.changed(e)
}

// hasCameraOf はドローンがレポートのカメラを持つかどうかを返す. フレームに関するものではないレポートにはカメラは不要である.
func (e *aircraft) hasCameraOf(r *pb.EstimatorReport) bool {
	if r.CameraId == "" && r.FrameSeq == nil && r.CameraPose == nil {
		return true
	}
	return slices.ContainsFunc(e.state.Cameras, func(c *pb.Camera) bool { return c.Id == r.CameraId })
}

// checkReport はドローンに依存しないフィールドを確認する.
// JSON は NaN を運べる. NaN の位置は範囲外になることがないため, ドローンを飛ばすプログラムに届いてはならない.
func checkReport(r *pb.EstimatorReport) error {
	if !sourcePattern.MatchString(r.GetSource()) {
		return fmt.Errorf("source に使えるのは英字, 数字, および \"._-\" のみです: %q", r.GetSource())
	}
	if _, known := pb.TrackingState_name[int32(r.TrackingState)]; !known || r.TrackingState == pb.TrackingState_TRACKING_STATE_UNSPECIFIED {
		return fmt.Errorf("tracking_state が既知の状態ではありません: %v", r.TrackingState)
	}
	if r.Confidence != nil && !(*r.Confidence >= 0 && *r.Confidence <= 1) {
		return fmt.Errorf("confidence は 0 から 1 の間でなければなりません: %v", *r.Confidence)
	}
	if r.CameraPose == nil {
		return nil
	}
	p, q := r.CameraPose.Position, r.CameraPose.Orientation
	if p == nil || q == nil {
		return errors.New("camera_pose には position と orientation の両方が必要です")
	}
	if d := p.X*p.X + p.Y*p.Y + p.Z*p.Z; math.IsNaN(d) || math.IsInf(d, 0) {
		return fmt.Errorf("position は有限の値でなければなりません: %v", p)
	}
	if n := math.Sqrt(q.X*q.X + q.Y*q.Y + q.Z*q.Z + q.W*q.W); !(math.Abs(n-1) <= 0.01) {
		return fmt.Errorf("orientation は単位クォータニオンでなければなりません: 長さは %v です", n)
	}
	return nil
}
