// Package virtual は, 仮想の機体の運動とドライバを提供する.
package virtual

import (
	"errors"
	"math"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
)

// ModelName と ModelSemanticVersion は, 一次遅れの運動モデルの名前と Semantic Versioning のバージョン.
// 同じ入力で運動が変わる修正ではバージョンを上げる.
// 互換性のない設定やモデルの意味の変更は major, 互換性のある機能の追加は minor, 不具合修正は patch を上げる.
const (
	ModelName            = "first-order"
	ModelSemanticVersion = "1.0.0"
)

// Parameters は, 一次遅れのモデルを再現するために記録する値. DefaultParameters から変更して使う.
type Parameters struct {
	Name            string `json:"name"`
	SemanticVersion string `json:"semantic_version"`
	// 最大の水平速度 (m/s) と鉛直速度 (m/s), 右旋回の角速度 (rad/s).
	HorizontalSpeedMPS float64 `json:"horizontal_speed_mps"`
	VerticalSpeedMPS   float64 `json:"vertical_speed_mps"`
	YawRateRadPS       float64 `json:"yaw_rate_rad_ps"`
	// 速度とヨー角速度の一次遅れの時定数 (s).
	VelocityTauS float64 `json:"velocity_tau_s"`
	YawTauS      float64 `json:"yaw_tau_s"`
	// 水平加速度に対する最大の傾き (rad).
	MaxTiltRad float64 `json:"max_tilt_rad"`
	// 離陸時のモータ始動までの時間 (s), 上昇にかかる時間 (s), および目標の高さ (m).
	SpinupS        float64 `json:"spinup_s"`
	TakeoffTimeS   float64 `json:"takeoff_time_s"`
	TakeoffHeightM float64 `json:"takeoff_height_m"`
	// 着陸時の降下速度 (m/s) と, 接地時の距離センサの高さ (m).
	LandingSpeedMPS float64 `json:"landing_speed_mps"`
	GroundSensorM   float64 `json:"ground_sensor_m"`
	// モータの動作中および停止中のバッテリ消費量 (%/s).
	FlightDrainPS float64 `json:"flight_drain_percent_ps"`
	IdleDrainPS   float64 `json:"idle_drain_percent_ps"`
}

// DefaultParameters は, 実機の計測が揃うまで使う仮の値を返す.
// RC の範囲が -100 から 100 なので最大速度を 1 m/s と仮定し, ヨーは 90 度/s, 応答と傾きは小型機を想定した推定値とする.
// 実機の離陸命令からモータの時間が初めて増えるまでの約 1.3 s をもとに, 始動まで 0.3 s とした.
// 離陸の高さ, 降下速度, および飛行中にバッテリが約 13 分持つという値も推定である.
func DefaultParameters() Parameters {
	return Parameters{
		Name: ModelName, SemanticVersion: ModelSemanticVersion,
		HorizontalSpeedMPS: 1, VerticalSpeedMPS: 1, YawRateRadPS: math.Pi / 2,
		VelocityTauS: 0.25, YawTauS: 0.2, MaxTiltRad: math.Pi / 6,
		SpinupS: 0.3, TakeoffTimeS: 1.7, TakeoffHeightM: 0.8,
		LandingSpeedMPS: 0.35, GroundSensorM: 0.05,
		FlightDrainPS: 100.0 / (13 * 60), IdleDrainPS: 100.0 / 3600,
	}
}

// ModelInfo は, 運動モデルを記録や比較で識別するための名前とバージョン.
type ModelInfo struct {
	Name            string `json:"name"`
	SemanticVersion string `json:"semantic_version"`
}

// Phase は, 機体の運動の状態.
type Phase string

const (
	Grounded  Phase = "grounded"
	TakingOff Phase = "taking_off"
	Flying    Phase = "flying"
	Landing   Phase = "landing"
	Falling   Phase = "falling"
)

// Vector3 は, 左, 上, 前の右手系のベクトル.
type Vector3 struct{ X, Y, Z float64 }

// Quaternion は, 機体軸から機体ローカル空間への単位クォータニオン.
type Quaternion struct{ X, Y, Z, W float64 }

// State は, 機体中心の真の状態. 空間の原点は最初の接地点で, +Z は最初の機首の向き, +Y は鉛直上向き.
type State struct {
	Elapsed          time.Duration
	Phase            Phase
	PositionM        Vector3
	VelocityMPS      Vector3
	AccelerationMPS2 Vector3 // 空間軸の運動加速度.
	Attitude         Quaternion
	AngularVelocity  Vector3 // 空間軸の角速度 (rad/s).
	GroundDistanceM  float64
	MotorsOn         bool
	MotorTimeS       float64
	BatteryPercent   float64
}

// Model は, 時刻の進行を明示的に与える 1 機分の運動モデル.
// 同じ初期状態, 命令, Step の時間列で同じ状態を返す. 呼び出し元が直列化する.
// Takeoff と Land は命令を受け付けた時に戻る. Landing 中の Land は降下を継続する.
type Model interface {
	Info() ModelInfo
	State() State
	Step(elapsed time.Duration)
	Takeoff() error
	Land() error
	Emergency()
	SetRC(driver.RC)
}

var (
	// ErrFlightState は, 現在の飛行状態では命令を実行できない時のエラー.
	ErrFlightState = errors.New("virtual: 現在の飛行状態では命令を実行できません")
	// ErrParameters は, モデルの種類, バージョン, または値が正しくない時のエラー.
	ErrParameters = errors.New("virtual: モデルの設定が正しくありません")
)

// SimpleModel は, 速度と角速度の一次遅れで運動を近似するモデル.
type SimpleModel struct {
	p              Parameters
	state          State
	rc             driver.RC
	yaw, yawRate   float64 // 右に旋回する向きが正.
	takeoffElapsed time.Duration
}

var _ Model = (*SimpleModel)(nil)

// NewSimpleModel は, 設定 p で接地して静止している機体を作る.
func NewSimpleModel(p Parameters) (*SimpleModel, error) {
	if p.Name != ModelName || p.SemanticVersion != ModelSemanticVersion ||
		!finiteNonnegative(p.SpinupS) || !finiteNonnegative(p.IdleDrainPS) || !finiteNonnegative(p.FlightDrainPS) ||
		p.MaxTiltRad >= math.Pi/2 {
		return nil, ErrParameters
	}
	for _, v := range []float64{p.HorizontalSpeedMPS, p.VerticalSpeedMPS, p.YawRateRadPS,
		p.VelocityTauS, p.YawTauS, p.MaxTiltRad, p.TakeoffTimeS, p.TakeoffHeightM, p.LandingSpeedMPS, p.GroundSensorM} {
		if !finiteNonnegative(v) || v == 0 {
			return nil, ErrParameters
		}
	}
	return &SimpleModel{p: p, state: State{
		Phase: Grounded, Attitude: Quaternion{W: 1}, GroundDistanceM: p.GroundSensorM, BatteryPercent: 100,
	}}, nil
}

func finiteNonnegative(v float64) bool {
	return v >= 0 && !math.IsInf(v, 0)
}

// Info は, Model を実装する.
func (m *SimpleModel) Info() ModelInfo { return ModelInfo{m.p.Name, m.p.SemanticVersion} }

// Parameters は, このモデルの値を返す.
func (m *SimpleModel) Parameters() Parameters { return m.p }

// State は, Model を実装する.
func (m *SimpleModel) State() State { return m.state }

// Takeoff は, 接地中の機体の離陸を開始する.
func (m *SimpleModel) Takeoff() error {
	if m.state.Phase != Grounded {
		return ErrFlightState
	}
	m.state.Phase = TakingOff
	m.takeoffElapsed = 0
	m.state.MotorsOn = m.p.SpinupS == 0
	m.rc = driver.RC{}
	return nil
}

// Land は, 離陸中または飛行中の機体の降下を開始する.
func (m *SimpleModel) Land() error {
	switch m.state.Phase {
	case Landing:
		return nil
	case TakingOff, Flying:
		m.rc = driver.RC{}
		if m.state.PositionM.Y == 0 {
			m.ground()
		} else {
			m.state.Phase = Landing
		}
		return nil
	default:
		return ErrFlightState
	}
}

// Emergency は, モータを即座に止める. 空中なら落下する.
func (m *SimpleModel) Emergency() {
	m.rc = driver.RC{}
	m.state.MotorsOn = false
	m.yawRate = 0
	m.state.AngularVelocity = Vector3{}
	if m.state.PositionM.Y == 0 {
		m.ground()
	} else {
		m.state.Phase = Falling
		m.state.AccelerationMPS2 = Vector3{Y: -gravity}
	}
}

// SetRC は, 離陸中または飛行中の RC の値を保持する. 次の RC が届くまで有効.
func (m *SimpleModel) SetRC(rc driver.RC) {
	if m.state.Phase == TakingOff || m.state.Phase == Flying {
		m.rc = rc.Clamp()
	}
}

const (
	gravity = 9.80665 // 標準重力加速度 (m/s²).
	maxStep = 10 * time.Millisecond
)

// Step は, 最大 10 ms ごとに状態を進める. 0 以下の時間は何もしない.
func (m *SimpleModel) Step(elapsed time.Duration) {
	for elapsed > 0 {
		dt := min(elapsed, maxStep)
		m.step(dt)
		m.state.Elapsed += dt
		elapsed -= dt
	}
}

func (m *SimpleModel) step(elapsed time.Duration) {
	dt := elapsed.Seconds()
	s := &m.state
	motorS := 0.0
	switch s.Phase {
	case TakingOff:
		motorS = m.stepTakeoff(elapsed)
	case Flying:
		m.stepFlight(dt, false)
		motorS = dt
	case Landing:
		// 接地までの時間だけモータを動かす.
		motorS = min(dt, s.PositionM.Y/m.p.LandingSpeedMPS)
		m.stepFlight(motorS, true)
	case Falling:
		hit := (s.VelocityMPS.Y + math.Sqrt(s.VelocityMPS.Y*s.VelocityMPS.Y+2*gravity*s.PositionM.Y)) / gravity
		fall := min(dt, hit)
		s.PositionM = s.PositionM.add(s.VelocityMPS.scale(fall)).add(Vector3{Y: -gravity * fall * fall / 2})
		s.VelocityMPS.Y -= gravity * fall
		if hit <= dt {
			m.ground()
		}
	}
	if s.Phase != TakingOff && s.PositionM.Y <= 0 && (s.Phase != Grounded || s.MotorsOn) {
		m.ground()
	}
	s.MotorTimeS += motorS
	s.BatteryPercent = max(0, s.BatteryPercent-m.p.FlightDrainPS*motorS-m.p.IdleDrainPS*(dt-motorS))
	s.GroundDistanceM = s.PositionM.Y + m.p.GroundSensorM
}

// stepTakeoff は, 始動の後, 速度が両端で 0 となる三次曲線で上昇する.
func (m *SimpleModel) stepTakeoff(elapsed time.Duration) float64 {
	s := &m.state
	before := max(0, m.takeoffElapsed.Seconds()-m.p.SpinupS)
	m.takeoffElapsed += elapsed
	after := max(0, m.takeoffElapsed.Seconds()-m.p.SpinupS)
	s.MotorsOn = m.takeoffElapsed.Seconds() >= m.p.SpinupS
	u := min(1, after/m.p.TakeoffTimeS)
	s.PositionM.Y = m.p.TakeoffHeightM * u * u * (3 - 2*u)
	s.VelocityMPS.Y = m.p.TakeoffHeightM * 6 * u * (1 - u) / m.p.TakeoffTimeS
	if after > 0 && u < 1 {
		s.AccelerationMPS2.Y = m.p.TakeoffHeightM * (6 - 12*u) / (m.p.TakeoffTimeS * m.p.TakeoffTimeS)
	}
	if u == 1 {
		s.Phase = Flying
		s.AccelerationMPS2 = Vector3{}
	}
	return min(elapsed.Seconds(), after-before)
}

func (m *SimpleModel) stepFlight(dt float64, landing bool) {
	if dt <= 0 {
		m.ground()
		return
	}
	s := &m.state
	rc := m.rc
	targetYaw := rc.Yaw * m.p.YawRateRadPS
	yawAlpha := -math.Expm1(-dt / m.p.YawTauS)
	dyaw := targetYaw*dt + (m.yawRate-targetYaw)*m.p.YawTauS*yawAlpha
	m.yawRate += (targetYaw - m.yawRate) * yawAlpha
	heading := attitude(m.yaw+dyaw/2, 0, 0)
	m.yaw = math.Remainder(m.yaw+dyaw, 2*math.Pi)
	// 水平速度はヨーに合わせ, 最大速度に収まるようにする. 上下は鉛直方向.
	horizontal := Vector3{X: -rc.Right, Z: rc.Forward}
	target := heading.rotate(horizontal.scale(m.p.HorizontalSpeedMPS / max(1, math.Hypot(horizontal.X, horizontal.Z))))
	target.Y = rc.Up * m.p.VerticalSpeedMPS
	if landing {
		target.Y = -m.p.LandingSpeedMPS
		s.VelocityMPS.Y = target.Y
	}
	alpha := -math.Expm1(-dt / m.p.VelocityTauS)
	diff := target.sub(s.VelocityMPS)
	s.PositionM = s.PositionM.add(target.scale(dt)).sub(diff.scale(m.p.VelocityTauS * alpha))
	s.VelocityMPS = s.VelocityMPS.add(diff.scale(alpha))
	s.AccelerationMPS2 = target.sub(s.VelocityMPS).scale(1 / m.p.VelocityTauS)
	// 加速する向きへ傾ける. 機首上げと右への傾きが正.
	accel := attitude(m.yaw, 0, 0).inverse().rotate(s.AccelerationMPS2)
	pitch := math.Atan2(-accel.Z, gravity)
	roll := math.Atan2(-accel.X, gravity)
	tiltScale := m.p.MaxTiltRad / max(m.p.MaxTiltRad, math.Hypot(pitch, roll))
	next := attitude(m.yaw, pitch*tiltScale, roll*tiltScale)
	s.AngularVelocity = angularVelocity(s.Attitude, next, dt)
	s.Attitude = next
	if landing && s.PositionM.Y <= 1e-12 {
		m.ground()
	}
}

func (m *SimpleModel) ground() {
	s := &m.state
	s.Phase, s.MotorsOn = Grounded, false
	s.PositionM.Y = 0
	s.VelocityMPS, s.AccelerationMPS2, s.AngularVelocity = Vector3{}, Vector3{}, Vector3{}
	s.Attitude = attitude(m.yaw, 0, 0)
	m.yawRate = 0
	m.rc = driver.RC{}
}
