package telemetry

import (
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

// FormatTello は, payload が Tello EDU SDK 2.0 の状態文字列である形式. "<項目>:<値>;" が並び, 改行で終わる.
//
// 姿勢, 速度, 加速度, および気圧の高度は, 軸の向きや単位を実機で確かめるまで変換せず, 未設定のままにする.
var FormatTello = Format{Name: "tello.state", SchemaVersion: 1}

func init() {
	register(FormatTello, convertTello)
}

// convertTello は, 意味の分かっている項目だけを変換する. 知らない項目は, 値の形を問わず無視する. 無い項目は未設定にする.
func convertTello(payload []byte) (*dronev1alpha1.Telemetry, error) {
	t := &dronev1alpha1.Telemetry{}
	for item := range strings.SplitSeq(strings.TrimSpace(string(payload)), ";") {
		if item == "" {
			continue
		}
		key, value, ok := strings.Cut(item, ":")
		if !ok {
			return nil, fmt.Errorf("項目に値がありません: %q", item)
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
		case "bat":
			v, err := strconv.ParseUint(value, 10, 32)
			if err != nil || v > 100 {
				return nil, fmt.Errorf("バッテリーの残量が正しくありません: %q", item)
			}
			t.BatteryPercent = proto.Uint32(uint32(v))
			continue
		default:
			continue
		}
		v, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("値が整数ではありません: %q", item)
		}
		*field = proto.Float64(float64(v) / scale)
	}
	return t, nil
}
