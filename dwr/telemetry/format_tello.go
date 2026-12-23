package telemetry

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

// FormatTello は, payload が Tello EDU SDK 2.0 の状態文字列である形式. "<項目>:<値>;" が並び, 改行で終わる.
//
// 角度, 加速度, および baro の意味は 2026-12-22 に Tello EDU 実機で確認した:
//   - pitch, roll, および yaw は整数の角度 (度) で, 機首を上げる向き, 右側を下げる向き, および上から見て右に回る向きが正.
//     yaw は北ではなく, 電源投入時に機体が向いていた方位で 0 になる.
//   - agx, agy, および agz は, 機体の前, 右, 下の軸に沿った加速度計の読み値 (重力を含む) で, 単位は 0.001 g.
//     水平に置かれた機体は, 約 -1000 の agz を返す.
//   - baro はメートル単位の高度で, その原点には意味がない.
//
// 速度は 2026-12-23 の実機の Tello EDU での 2 回の飛行で確認した:
//   - vgx, vgy, および vgz は機体軸ではなく, 電源投入時の機首方位を基準とした前, 右, 下の軸で表され,
//     すべての符号が反転している: 上昇すると vgz が正になる.
//   - 単位は 0.1 m/s であり, 値は整数であるため, ゆっくりとした動きは 0 として読み取られる.
var FormatTello = Format{Name: "tello.state", SchemaVersion: 1}

// standardGravity は 1 g を m/s² に変換する.
const standardGravity = 9.80665

func init() {
	register(FormatTello, convertTello)
}

// convertTello は, 意味の分かっている項目だけを変換する. 知らない項目は, 値の形を問わず無視する. 無い項目は未設定にする.
// 姿勢と加速度は, 3 つの項目がすべて揃っている時だけ設定する.
func convertTello(payload []byte) (*dronev1alpha1.Telemetry, error) {
	t := &dronev1alpha1.Telemetry{}
	// vectors は pitch, roll, yaw, agx, agy, および agz を保持し, ループの後にまとめて変換する.
	// vgx, vgy, および vgz も保持する.
	vectors := map[string]float64{}
	for item := range strings.SplitSeq(strings.TrimSpace(string(payload)), ";") {
		if item == "" {
			continue
		}
		key, value, ok := strings.Cut(item, ":")
		if !ok {
			return nil, fmt.Errorf("項目に値がありません: %q", item)
		}
		switch key {
		case "pitch", "roll", "yaw", "vgx", "vgy", "vgz":
			v, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("値が整数ではありません: %q", item)
			}
			vectors[key] = float64(v)
			continue
		case "agx", "agy", "agz", "baro":
			v, err := strconv.ParseFloat(value, 64)
			if err != nil || math.IsInf(v, 0) || math.IsNaN(v) {
				return nil, fmt.Errorf("値が数値ではありません: %q", item)
			}
			if key == "baro" {
				t.BarometricAltitudeM = proto.Float64(v)
			} else {
				vectors[key] = v
			}
			continue
		case "bat":
			v, err := strconv.ParseUint(value, 10, 32)
			if err != nil || v > 100 {
				return nil, fmt.Errorf("バッテリの残量が正しくありません: %q", item)
			}
			t.BatteryPercent = proto.Uint32(uint32(v))
			continue
		}
		var field **float64
		scale := 1.0
		switch key {
		case "h":
			field, scale = &t.HeightM, 100
		case "tof":
			field, scale = &t.GroundDistanceM, 100
		case "templ":
			field = &t.TemperatureMinC
		case "temph":
			field = &t.TemperatureMaxC
		case "time":
			field = &t.MotorTimeS
		default:
			continue
		}
		v, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("値が整数ではありません: %q", item)
		}
		// 距離を測れない時に実機から届く tof:6553 は, 距離なしとして扱う.
		if key == "tof" && v == 6553 {
			t.GroundDistanceM = nil
			continue
		}
		*field = proto.Float64(float64(v) / scale)
	}
	if pitch, roll, yaw, ok := three(vectors, "pitch", "roll", "yaw"); ok {
		t.Attitude = telloAttitude(pitch, roll, yaw)
	}
	if front, right, down, ok := three(vectors, "agx", "agy", "agz"); ok {
		// 変わるのは軸の順序と符号だけ: 前, 右, 下が左, 上, 前になる.
		g := standardGravity / 1000
		t.Acceleration = &dronev1alpha1.Vector3{X: -right * g, Y: -down * g, Z: front * g}
	}
	if back, left, up, ok := three(vectors, "vgx", "vgy", "vgz"); ok {
		// 変わるのは軸の順序と単位, および後ろを前にする符号である: 左, 上, 後ろが左, 上, 前になる.
		local := [3]float64{left / 10, up / 10, -back / 10}
		t.VelocityLocal = &dronev1alpha1.Vector3{X: local[0], Y: local[1], Z: local[2]}
		if q := t.Attitude; q != nil {
			// 機体軸の速度は, ローカルの速度を姿勢で逆回転させたものである: q⁻¹ v q.
			body := rotate(&dronev1alpha1.Quaternion{X: -q.X, Y: -q.Y, Z: -q.Z, W: q.W}, local)
			t.VelocityBody = &dronev1alpha1.Vector3{X: body[0], Y: body[1], Z: body[2]}
		}
	}
	return t, nil
}

// three はキー a, b, および c の値と, それらがすべて揃っているかどうかを返す.
func three(m map[string]float64, a, b, c string) (va, vb, vc float64, ok bool) {
	va, okA := m[a]
	vb, okB := m[b]
	vc, okC := m[c]
	return va, vb, vc, okA && okB && okC
}

// telloAttitude は Tello の角度 (度) を標準のクォータニオンに変換する.
//
// Tello の角度は, 機体軸の前, 右, 下に対する通常の yaw, pitch, roll の順序のように振る舞い, その空間の軸は
// 電源投入時の方位の前, 右, 下になる.
// 回転の順序は仮定である: 実機では一度に 1 つの角度しか確認していない.
// クォータニオンはそれらの軸で計算してからベクトル部を標準の軸 (左, 上, 前) に移すが,
// これは機体と空間の両方に対する同じ回転である.
func telloAttitude(pitchDeg, rollDeg, yawDeg float64) *dronev1alpha1.Quaternion {
	half := func(deg float64) (sin, cos float64) { return math.Sincos(deg * math.Pi / 360) }
	sr, cr := half(rollDeg)
	sp, cp := half(pitchDeg)
	sy, cy := half(yawDeg)
	w := cr*cp*cy + sr*sp*sy
	front := sr*cp*cy - cr*sp*sy
	right := cr*sp*cy + sr*cp*sy
	down := cr*cp*sy - sr*sp*cy
	return &dronev1alpha1.Quaternion{X: -right, Y: -down, Z: front, W: w}
}

// rotate は q v q⁻¹ を返す.
func rotate(q *dronev1alpha1.Quaternion, v [3]float64) [3]float64 {
	u := [3]float64{q.GetX(), q.GetY(), q.GetZ()}
	w := q.GetW()
	cross := func(a, b [3]float64) [3]float64 {
		return [3]float64{a[1]*b[2] - a[2]*b[1], a[2]*b[0] - a[0]*b[2], a[0]*b[1] - a[1]*b[0]}
	}
	t := cross(u, v)
	for i := range t {
		t[i] *= 2
	}
	c := cross(u, t)
	return [3]float64{v[0] + w*t[0] + c[0], v[1] + w*t[1] + c[1], v[2] + w*t[2] + c[2]}
}
