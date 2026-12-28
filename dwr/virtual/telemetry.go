package virtual

import (
	"math"

	"google.golang.org/protobuf/proto"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

func vector(v Vector3) *dronev1alpha1.Vector3 {
	return &dronev1alpha1.Vector3{X: v.X, Y: v.Y, Z: v.Z}
}

func telemetryState(s State) *dronev1alpha1.Telemetry {
	q := s.Attitude
	return &dronev1alpha1.Telemetry{
		Attitude:        &dronev1alpha1.Quaternion{X: q.X, Y: q.Y, Z: q.Z, W: q.W},
		VelocityBody:    vector(q.inverse().rotate(s.VelocityMPS)),
		VelocityLocal:   vector(s.VelocityMPS),
		Acceleration:    vector(q.inverse().rotate(s.AccelerationMPS2.add(Vector3{Y: gravity}))),
		HeightM:         proto.Float64(s.PositionM.Y),
		GroundDistanceM: proto.Float64(s.GroundDistanceM),
		BatteryPercent:  proto.Uint32(uint32(math.Round(s.BatteryPercent))),
		// 実機と同じく, 合計を秒単位で報告する.
		MotorTimeS: proto.Float64(math.Floor(s.MotorTimeS + 1e-9)),
	}
}

func sendTelemetry(sink driver.Sink, s State, at monotime.Time) {
	// Telemetry は数値のみを持つので, シリアライズできない値はない.
	payload, err := proto.Marshal(telemetryState(s))
	if err == nil {
		sink.Telemetry(telemetry.Raw(telemetry.FormatDWR, at, payload))
	}
}
