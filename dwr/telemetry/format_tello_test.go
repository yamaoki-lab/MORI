package telemetry

import (
	"math"
	"testing"

	"google.golang.org/protobuf/proto"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

func TestConvertTello(t *testing.T) {
	const g = 9.80665 / 1000
	for _, tt := range []struct {
		name    string
		payload string
		want    *dronev1alpha1.Telemetry
	}{
		{
			name: "全ての項目",
			payload: "mid:-1;x:-100;y:-100;z:-100;mpry:0,0,0;pitch:3;roll:-2;yaw:90;vgx:1;vgy:-2;vgz:3;" +
				"templ:60;temph:63;tof:85;h:-20;bat:87;baro:123.45;time:12;agx:-7.00;agy:1.00;agz:-999.00;\r\n",
			want: &dronev1alpha1.Telemetry{
				Attitude:            telloAttitude(3, -2, 90),
				Acceleration:        &dronev1alpha1.Vector3{X: -1 * g, Y: 999 * g, Z: -7 * g},
				VelocityLocal:       &dronev1alpha1.Vector3{X: -0.2, Y: 0.3, Z: -0.1},
				VelocityBody:        velocityBody(telloAttitude(3, -2, 90), [3]float64{-0.2, 0.3, -0.1}),
				HeightM:             proto.Float64(-0.2),
				GroundDistanceM:     proto.Float64(0.85),
				BarometricAltitudeM: proto.Float64(123.45),
				BatteryPercent:      proto.Uint32(87),
				TemperatureMinC:     proto.Float64(60),
				TemperatureMaxC:     proto.Float64(63),
				MotorTimeS:          proto.Float64(12),
			},
		},
		{
			name:    "0 と届かなかった項目を区別する",
			payload: "h:0;bat:0;",
			want:    &dronev1alpha1.Telemetry{HeightM: proto.Float64(0), BatteryPercent: proto.Uint32(0)},
		},
		{
			name:    "地面までの距離を測れない",
			payload: "tof:6553;h:1;bat:87;",
			want:    &dronev1alpha1.Telemetry{HeightM: proto.Float64(0.01), BatteryPercent: proto.Uint32(87)},
		},
		{
			name:    "姿勢と加速度は 3 つ揃った時だけ",
			payload: "pitch:1;roll:2;agx:1.00;agz:-1000.00;vgx:1;vgy:2;",
			want:    &dronev1alpha1.Telemetry{},
		},
		{
			name:    "pitch だけ無い時は姿勢を未設定にする",
			payload: "roll:2;yaw:3;",
			want:    &dronev1alpha1.Telemetry{},
		},
		{
			name:    "姿勢が無ければ機体軸の速度は未設定",
			payload: "vgx:1;vgy:2;vgz:3;",
			want:    &dronev1alpha1.Telemetry{VelocityLocal: &dronev1alpha1.Vector3{X: 0.2, Y: 0.3, Z: -0.1}},
		},
		{
			name:    "知らない項目",
			payload: "new:a:b;bat:100;other:;",
			want:    &dronev1alpha1.Telemetry{BatteryPercent: proto.Uint32(100)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Convert(Raw(FormatTello, 42, []byte(tt.payload)))
			if err != nil {
				t.Fatal(err)
			}
			tt.want.ReceiveMonoNs = 42
			// 機体軸の速度は異なる計算から得られるため, 許容誤差を設けて比較する.
			gb, wb := got.GetVelocityBody(), tt.want.GetVelocityBody()
			if !near([3]float64{gb.GetX(), gb.GetY(), gb.GetZ()}, [3]float64{wb.GetX(), wb.GetY(), wb.GetZ()}) || (gb == nil) != (wb == nil) {
				t.Errorf("velocity_body = %v, want %v", gb, wb)
			}
			got.VelocityBody, tt.want.VelocityBody = nil, nil
			if !proto.Equal(got, tt.want) {
				t.Errorf("変換結果は %v でした. 期待値は %v です", got, tt.want)
			}
		})
	}
}

func TestConvertTelloBrokenPayload(t *testing.T) {
	for _, payload := range []string{"ok", "bat:87;h", "h:;", "h:1.5;", "tof:NaN;", "templ:x;", "temph:x;", "time:x;", "bat:-1;", "bat:101;",
		"pitch:1.5;", "vgx:0.5;", "vgy:x;", "vgz:;", "roll:x;", "yaw:;", "agx:x;", "agy:NaN;", "agz:Inf;", "baro:-Inf;", "baro:x;"} {
		if got, err := Convert(Raw(FormatTello, 0, []byte(payload))); err == nil {
			t.Errorf("Convert(%q) = %v, want an error", payload, got)
		}
	}
}

// TestConvertTelloAxes は, 機体を手で傾けたり回したりした時に実機が返した値を使う.
func TestConvertTelloAxes(t *testing.T) {
	const g = 9.80665
	for _, tt := range []struct {
		name    string
		payload string
		// body は機体軸におけるベクトルで, local は姿勢によってそのベクトルが回転すべき先である.
		body, local [3]float64
		// acceleration は期待される加速度 (m/s²).
		acceleration [3]float64
	}{
		{
			name:         "水平に静止",
			payload:      "pitch:0;roll:0;yaw:0;agx:0.00;agy:0.00;agz:-1000.00;",
			body:         [3]float64{0, 0, 1},
			local:        [3]float64{0, 0, 1},
			acceleration: [3]float64{0, g, 0},
		},
		{
			// 実機は機首を上げた時に pitch:35 と agx:590 を返した.
			name:         "機首を 90° 上げる",
			payload:      "pitch:90;roll:0;yaw:0;agx:1000.00;agy:0.00;agz:0.00;",
			body:         [3]float64{0, 0, 1},
			local:        [3]float64{0, 1, 0},
			acceleration: [3]float64{0, 0, g},
		},
		{
			// 実機は左を下にして立てた時に roll:-88 と agy:1000 を返した.
			name:         "左を下にして立てる",
			payload:      "pitch:0;roll:-90;yaw:0;agx:0.00;agy:1000.00;agz:0.00;",
			body:         [3]float64{1, 0, 0},
			local:        [3]float64{0, -1, 0},
			acceleration: [3]float64{-g, 0, 0},
		},
		{
			// 実機を右に約 90° 回した時, yaw は約 85 増えた.
			name:         "右に 90° 回す",
			payload:      "pitch:0;roll:0;yaw:90;agx:0.00;agy:0.00;agz:-1000.00;",
			body:         [3]float64{0, 0, 1},
			local:        [3]float64{-1, 0, 0},
			acceleration: [3]float64{0, g, 0},
		},
		{
			name:         "右に 90° 回してから機首を上げる",
			payload:      "pitch:90;roll:0;yaw:90;agx:1000.00;agy:0.00;agz:0.00;",
			body:         [3]float64{1, 0, 0},
			local:        [3]float64{0, 0, 1},
			acceleration: [3]float64{0, 0, g},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Convert(Raw(FormatTello, 0, []byte(tt.payload)))
			if err != nil {
				t.Fatal(err)
			}
			q := got.GetAttitude()
			if n := q.GetX()*q.GetX() + q.GetY()*q.GetY() + q.GetZ()*q.GetZ() + q.GetW()*q.GetW(); math.Abs(n-1) > 1e-9 {
				t.Errorf("|attitude|² = %v, want 1", n)
			}
			if local := rotate(q, tt.body); !near(local, tt.local) {
				t.Errorf("attitude rotates %v to %v, want %v", tt.body, local, tt.local)
			}
			a := got.GetAcceleration()
			if acc := [3]float64{a.GetX(), a.GetY(), a.GetZ()}; !near(acc, tt.acceleration) {
				t.Errorf("acceleration = %v, want %v", acc, tt.acceleration)
			}
		})
	}
}

// TestTelloAttitudeAngles は, Tello と同じ符号を使う座標契約の表示式に対して角度を確認する.
func TestTelloAttitudeAngles(t *testing.T) {
	for _, angles := range [][3]float64{{0, 0, 0}, {20, 0, 0}, {0, -30, 0}, {0, 0, 120}, {10, 20, -150}, {-35, 15, 60}} {
		q := telloAttitude(angles[0], angles[1], angles[2])
		x, y, z, w := q.GetX(), q.GetY(), q.GetZ(), q.GetW()
		yaw := math.Atan2(-2*(x*z+w*y), 1-2*(x*x+y*y))
		pitch := math.Asin(max(-1, min(1, 2*(y*z-w*x))))
		roll := math.Atan2(2*(x*y+w*z), 1-2*(x*x+z*z))
		got := [3]float64{pitch, roll, yaw}
		for i := range got {
			got[i] *= 180 / math.Pi
		}
		if !near(got, angles) {
			t.Errorf("telloAttitude%v gives pitch, roll, yaw %v", angles, got)
		}
	}
}

func near(a, b [3]float64) bool {
	for i := range a {
		if math.Abs(a[i]-b[i]) > 1e-9 {
			return false
		}
	}
	return true
}

// TestConvertTelloVelocity は, 電源投入時の機首方位から旋回した後に実機が飛行中に返した値を使用する.
func TestConvertTelloVelocity(t *testing.T) {
	for _, tt := range []struct {
		name        string
		payload     string
		local, body [3]float64
	}{
		{
			// ドローンは -87 を向いて前へ移動中に vgy:1 を返した.
			name:    "左を向いて前へ",
			payload: "pitch:0;roll:0;yaw:-90;vgx:0;vgy:1;vgz:0;",
			local:   [3]float64{0.1, 0, 0},
			body:    [3]float64{0, 0, 0.1},
		},
		{
			// ドローンは 177 を向いて前へ移動中に vgx:1 を返した.
			name:    "後ろを向いて前へ",
			payload: "pitch:0;roll:0;yaw:180;vgx:1;vgy:0;vgz:0;",
			local:   [3]float64{0, 0, -0.1},
			body:    [3]float64{0, 0, 0.1},
		},
		{
			// ドローンは 177 を向いて右へ移動中に vgy:2 を返した.
			name:    "後ろを向いて右へ",
			payload: "pitch:0;roll:0;yaw:180;vgx:0;vgy:2;vgz:0;",
			local:   [3]float64{0.2, 0, 0},
			body:    [3]float64{-0.2, 0, 0},
		},
		{
			// ドローンは離陸時に約 0.55 m/s で上昇中に vgz:6 を, 着陸中に vgz:-5 を返した.
			name:    "上昇",
			payload: "pitch:0;roll:0;yaw:30;vgx:0;vgy:0;vgz:6;",
			local:   [3]float64{0, 0.6, 0},
			body:    [3]float64{0, 0.6, 0},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Convert(Raw(FormatTello, 0, []byte(tt.payload)))
			if err != nil {
				t.Fatal(err)
			}
			l, b := got.GetVelocityLocal(), got.GetVelocityBody()
			if local := [3]float64{l.GetX(), l.GetY(), l.GetZ()}; !near(local, tt.local) {
				t.Errorf("velocity_local = %v, want %v", local, tt.local)
			}
			if body := [3]float64{b.GetX(), b.GetY(), b.GetZ()}; !near(body, tt.body) {
				t.Errorf("velocity_body = %v, want %v", body, tt.body)
			}
		})
	}
}

// velocityBody は, テスト対象のコードを検証するため rotate(q⁻¹, ·) を使わずに計算した q⁻¹ v q を返す.
func velocityBody(q *dronev1alpha1.Quaternion, v [3]float64) *dronev1alpha1.Vector3 {
	// q⁻¹ v q の i 番目の座標は, v と rotate(q, e_i) の内積である.
	var b [3]float64
	for i := range 3 {
		var e [3]float64
		e[i] = 1
		r := rotate(q, e)
		b[i] = r[0]*v[0] + r[1]*v[1] + r[2]*v[2]
	}
	return &dronev1alpha1.Vector3{X: b[0], Y: b[1], Z: b[2]}
}
