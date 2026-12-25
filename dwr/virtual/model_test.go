package virtual

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
)

func newModel(t *testing.T) *SimpleModel {
	t.Helper()
	m, err := NewSimpleModel(DefaultParameters())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func flyingModel(t *testing.T) *SimpleModel {
	t.Helper()
	m := newModel(t)
	if err := m.Takeoff(); err != nil {
		t.Fatal(err)
	}
	m.Step(2 * time.Second)
	if m.State().Phase != Flying {
		t.Fatalf("離陸が完了していません: %+v", m.State())
	}
	return m
}

func near(t *testing.T, actual, want, tolerance float64) {
	t.Helper()
	if math.Abs(actual-want) > tolerance || math.IsNaN(actual) {
		t.Errorf("値が %g です. 期待値は %g です.", actual, want)
	}
}

func TestParameters(t *testing.T) {
	p := DefaultParameters()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var got Parameters
	if err := json.Unmarshal(raw, &got); err != nil || got != p {
		t.Fatalf("パラメータが復元できませんでした: %+v, %v", got, err)
	}
	m, err := NewSimpleModel(got)
	if err != nil || m.Info() != (ModelInfo{ModelName, ModelSemanticVersion}) || m.Parameters() != p {
		t.Fatal("モデルの識別情報が正しくありません.")
	}
	for _, change := range []func(*Parameters){
		func(p *Parameters) { p.SemanticVersion = "2.0.0" },
		func(p *Parameters) { p.VelocityTauS = 0 },
		func(p *Parameters) { p.YawRateRadPS = math.NaN() },
		func(p *Parameters) { p.HorizontalSpeedMPS = math.Inf(1) },
	} {
		bad := p
		change(&bad)
		if _, err := NewSimpleModel(bad); !errors.Is(err, ErrParameters) {
			t.Errorf("不正な設定が受け入れられました: %+v", bad)
		}
	}
}

func TestGroundAndTakeoff(t *testing.T) {
	m := newModel(t)
	if err := m.Land(); !errors.Is(err, ErrFlightState) {
		t.Fatal("地上で着陸の命令を受け付けました.")
	}
	m.SetRC(driver.RC{Right: 1, Forward: 1, Up: 1, Yaw: 1})
	m.Step(time.Second)
	s := m.State()
	if s.Phase != Grounded || s.PositionM != (Vector3{}) || s.VelocityMPS != (Vector3{}) || s.Attitude != (Quaternion{W: 1}) || s.MotorsOn || s.MotorTimeS != 0 || s.BatteryPercent >= 100 {
		t.Fatalf("地上の状態が正しくありません: %+v", s)
	}
	if err := m.Takeoff(); err != nil {
		t.Fatal(err)
	}
	if err := m.Takeoff(); !errors.Is(err, ErrFlightState) {
		t.Fatal("離陸中に新しい離陸が始まりました.")
	}
	m.Step(200 * time.Millisecond)
	if s := m.State(); s.PositionM.Y != 0 || s.MotorsOn {
		t.Fatal("始動待ちの間に上昇しました.")
	}
	m.Step(1100 * time.Millisecond)
	s = m.State()
	near(t, s.MotorTimeS, 1, 1e-10)
	if !s.MotorsOn || s.PositionM.Y <= 0 || s.PositionM.Y >= m.p.TakeoffHeightM {
		t.Fatalf("上昇中の状態が正しくありません: %+v", s)
	}
	m.Step(700 * time.Millisecond)
	s = m.State()
	if s.Phase != Flying || s.VelocityMPS != (Vector3{}) || s.PositionM.X != 0 || s.PositionM.Z != 0 {
		t.Fatalf("離陸後に静止しませんでした: %+v", s)
	}
	near(t, s.PositionM.Y, m.p.TakeoffHeightM, 1e-10)
}

func TestRCResponse(t *testing.T) {
	m := flyingModel(t)
	m.SetRC(driver.RC{Forward: 1})
	m.Step(250 * time.Millisecond)
	s := m.State()
	near(t, s.VelocityMPS.Z, 1-math.Exp(-1), 1e-10)
	near(t, s.PositionM.Z, 0.25*math.Exp(-1), 1e-10)
	if s.Attitude.rotate(Vector3{Z: 1}).Y >= 0 || s.AccelerationMPS2.Z <= 0 {
		t.Fatal("前への加速で機首が下がりませんでした.")
	}
	m.Step(time.Second)
	if m.State().VelocityMPS.Z < 0.99 {
		t.Fatal("RC が保持されていません.")
	}
	m.SetRC(driver.RC{})
	m.Step(time.Second)
	if m.State().VelocityMPS.Z > 0.02 {
		t.Fatal("RC が 0 でも停止しませんでした.")
	}

	m = flyingModel(t)
	m.SetRC(driver.RC{Right: 2})
	m.Step(250 * time.Millisecond)
	s = m.State()
	near(t, s.VelocityMPS.X, -(1 - math.Exp(-1)), 1e-10)
	if s.Attitude.rotate(Vector3{Y: 1}).X >= 0 {
		t.Fatal("右への加速で右側が下がりませんでした.")
	}
	m = flyingModel(t)
	m.SetRC(driver.RC{Up: 1})
	m.Step(250 * time.Millisecond)
	near(t, m.State().VelocityMPS.Y, 1-math.Exp(-1), 1e-10)
}

func TestAttitudeAxes(t *testing.T) {
	for _, tt := range []struct {
		q        Quaternion
		in, want Vector3
	}{
		{attitude(0, math.Pi/2, 0), Vector3{Z: 1}, Vector3{Y: 1}},
		{attitude(0, 0, math.Pi/2), Vector3{X: -1}, Vector3{Y: -1}},
		{attitude(math.Pi/2, 0, 0), Vector3{Z: 1}, Vector3{X: -1}},
		{attitude(math.Pi/2, math.Pi/2, 0), Vector3{Z: 1}, Vector3{Y: 1}},
		{attitude(0, math.Pi/2, math.Pi/2), Vector3{X: 1}, Vector3{Z: -1}},
	} {
		got := tt.q.rotate(tt.in)
		near(t, got.X, tt.want.X, 1e-10)
		near(t, got.Y, tt.want.Y, 1e-10)
		near(t, got.Z, tt.want.Z, 1e-10)
	}
	m := flyingModel(t)
	m.SetRC(driver.RC{Yaw: 1})
	m.Step(200 * time.Millisecond)
	s := m.State()
	if s.AngularVelocity.Y >= 0 || s.Attitude.rotate(Vector3{Z: 1}).X >= 0 {
		t.Fatal("正のヨーで右旋回しませんでした.")
	}
	yaw := m.p.YawRateRadPS * (0.2 - m.p.YawTauS*(1-math.Exp(-0.2/m.p.YawTauS)))
	near(t, s.Attitude.rotate(Vector3{Z: 1}).X, -math.Sin(yaw), 1e-10)
	near(t, s.Attitude.rotate(Vector3{Z: 1}).Z, math.Cos(yaw), 1e-10)
	m.Step(999 * time.Millisecond)
	m.SetRC(driver.RC{})
	m.Step(2 * time.Second)
	m.SetRC(driver.RC{Forward: 1})
	m.Step(time.Second)
	s = m.State()
	if s.VelocityMPS.X >= -0.8 {
		t.Fatalf("旋回後に機首の向きに進みませんでした: %+v", s.VelocityMPS)
	}
}

func TestTiltLimit(t *testing.T) {
	p := DefaultParameters()
	p.VelocityTauS, p.MaxTiltRad = 0.01, 0.1
	m, err := NewSimpleModel(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Takeoff(); err != nil {
		t.Fatal(err)
	}
	m.Step(2 * time.Second)
	m.SetRC(driver.RC{Right: 1, Forward: 1})
	m.Step(10 * time.Millisecond)
	q := m.State().Attitude
	if angle := 2 * math.Acos(q.W); angle > 0.101 || angle < 0.07 {
		t.Fatalf("傾きが上限値に収まっていません: %g rad", angle)
	}
}

func TestLandingAndEmergency(t *testing.T) {
	for _, command := range []string{"land", "emergency", "down"} {
		t.Run(command, func(t *testing.T) {
			m := flyingModel(t)
			m.SetRC(driver.RC{Forward: 1, Up: 1})
			m.Step(time.Second)
			before := m.State()
			switch command {
			case "land":
				if err := m.Land(); err != nil {
					t.Fatal(err)
				}
				m.SetRC(driver.RC{Up: 1, Forward: 1})
				m.Step(100 * time.Millisecond)
				if s := m.State(); s.Phase != Landing || s.VelocityMPS.Y >= 0 || s.VelocityMPS.Z >= before.VelocityMPS.Z || !s.MotorsOn {
					t.Fatalf("降下していません: %+v", s)
				}
			case "emergency":
				m.Emergency()
				s := m.State()
				if s.MotorsOn || s.Phase != Falling || s.MotorTimeS != before.MotorTimeS {
					t.Fatalf("モータがすぐに停止しませんでした: %+v", s)
				}
				m.Step(100 * time.Millisecond)
				m.Emergency()
				near(t, m.State().VelocityMPS.Y, before.VelocityMPS.Y-gravity*0.1, 1e-10)
				m.SetRC(driver.RC{Up: 1})
			case "down":
				m.SetRC(driver.RC{Up: -1})
			}
			for range 1000 {
				m.Step(10 * time.Millisecond)
				if m.State().PositionM.Y < 0 {
					t.Fatal("地面より下に移動しました.")
				}
			}
			s := m.State()
			if s.Phase != Grounded || s.PositionM.Y != 0 || s.VelocityMPS != (Vector3{}) || s.MotorsOn {
				t.Fatalf("接地後の状態が正しくありません: %+v", s)
			}
			if command == "emergency" {
				near(t, s.MotorTimeS, before.MotorTimeS, 1e-10)
			} else if s.MotorTimeS <= before.MotorTimeS {
				t.Fatal("降下中のモータ時間が増えませんでした.")
			}
			m.SetRC(driver.RC{Right: 1, Up: 1, Yaw: 1})
			m.Step(time.Second)
			if after := m.State(); after.PositionM != s.PositionM || after.MotorTimeS != s.MotorTimeS || after.MotorsOn || after.Phase != Grounded {
				t.Fatal("接地後に RC で動いています.")
			}
		})
	}
}

func TestReplayRC(t *testing.T) {
	samples := []RCSample{{0, driver.RC{Forward: 1}}, {500 * time.Millisecond, driver.RC{Right: 1}}, {time.Second, driver.RC{}}}
	first, second := flyingModel(t), flyingModel(t)
	a, err := ReplayRC(first, samples)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ReplayRC(second, samples)
	if err != nil || !reflect.DeepEqual(a, b) || a[1].State.PositionM.Z <= 0 || a[2].State.PositionM.X >= 0 || a[2].At != time.Second {
		t.Fatalf("再生結果が正しくありません: %+v, %v", a, err)
	}
	before := first.State()
	if _, err := ReplayRC(first, []RCSample{{At: time.Second}, {At: 0}}); err == nil || first.State() != before {
		t.Fatal("逆順の時刻が受け入れられました.")
	}
}
