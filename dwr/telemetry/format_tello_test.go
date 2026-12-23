package telemetry

import (
	"testing"

	"google.golang.org/protobuf/proto"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

func TestConvertTello(t *testing.T) {
	for _, tt := range []struct {
		name    string
		payload string
		want    *dronev1alpha1.Telemetry
	}{
		{
			// 軸や単位を確かめていない項目 (姿勢, 速度, 加速度, 気圧) は, 届いても未設定のままにする.
			name: "全ての項目",
			payload: "mid:-1;x:-100;y:-100;z:-100;mpry:0,0,0;pitch:3;roll:-2;yaw:90;vgx:1;vgy:-2;vgz:3;" +
				"templ:60;temph:63;tof:85;h:-20;bat:87;baro:123.45;time:12;agx:-7.00;agy:1.00;agz:-999.00;\r\n",
			want: &dronev1alpha1.Telemetry{
				HeightM:         proto.Float64(-0.2),
				GroundDistanceM: proto.Float64(0.85),
				BatteryPercent:  proto.Uint32(87),
				TemperatureMinC: proto.Float64(60),
				TemperatureMaxC: proto.Float64(63),
				MotorTimeS:      proto.Float64(12),
			},
		},
		{
			name:    "0 と届かなかった項目を区別する",
			payload: "h:0;bat:0;",
			want:    &dronev1alpha1.Telemetry{HeightM: proto.Float64(0), BatteryPercent: proto.Uint32(0)},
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
			if !proto.Equal(got, tt.want) {
				t.Errorf("Convert = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConvertTelloBrokenPayload(t *testing.T) {
	for _, payload := range []string{"ok", "bat:87;h", "h:;", "h:1.5;", "tof:NaN;", "templ:x;", "temph:x;", "time:x;", "bat:-1;", "bat:101;"} {
		if got, err := Convert(Raw(FormatTello, 0, []byte(payload))); err == nil {
			t.Errorf("Convert(%q) = %v, want an error", payload, got)
		}
	}
}
