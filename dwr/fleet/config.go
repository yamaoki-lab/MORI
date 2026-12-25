package fleet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/tello"
	"github.com/yamaoki-lab/MORI/dwr/virtual"
)

// ErrInvalidConfig は, 対応しないドライバや設定を指定した時のエラー.
var ErrInvalidConfig = errors.New("fleet: 機体の設定が正しくありません")

func driverID(cfg *pb.DroneConfig) string {
	switch cfg.GetDriver().(type) {
	case *pb.DroneConfig_Tello:
		return "tello"
	case *pb.DroneConfig_Virtual:
		return "virtual"
	default:
		return ""
	}
}

func virtualModel(p virtual.Parameters) *pb.MotionModel {
	data, _ := json.Marshal(p) // 既に検証された有限の数値を使う.
	var fields map[string]any
	json.Unmarshal(data, &fields)
	delete(fields, "name")
	delete(fields, "semantic_version")
	params, _ := structpb.NewStruct(fields)
	return &pb.MotionModel{Name: p.Name, SemanticVersion: p.SemanticVersion, Parameters: params}
}

// ListDriverTypes は, 構築できるドライバ, 既定の設定, および同時に存在できる最大台数を返す.
func ListDriverTypes() []*pb.DriverType {
	return []*pb.DriverType{
		{DriverId: "tello", DisplayName: "Tello EDU", MaxDrones: 1, DefaultConfig: &pb.DroneConfig{Driver: &pb.DroneConfig_Tello{Tello: &pb.TelloConfig{Addr: tello.DefaultAddr, VideoPacketSize: tello.DefaultVideoPacketSize}}}},
		{DriverId: "virtual", DisplayName: "仮想機", DefaultConfig: &pb.DroneConfig{Driver: &pb.DroneConfig_Virtual{Virtual: &pb.VirtualConfig{
			Model: virtualModel(virtual.DefaultParameters()), TelemetryInterval: durationpb.New(100 * time.Millisecond), VideoInterval: durationpb.New(40 * time.Millisecond),
		}}}},
	}
}

// buildDriver は, 未設定の項目を補い, 実際に使う設定とドライバを返す.
func buildDriver(cfg *pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error) {
	if cfg == nil {
		return nil, nil, ErrInvalidConfig
	}
	cfg = proto.CloneOf(cfg)
	switch c := cfg.GetDriver().(type) {
	case *pb.DroneConfig_Tello:
		if c.Tello == nil {
			c.Tello = &pb.TelloConfig{}
		}
		t := c.Tello
		if t.Addr == "" {
			t.Addr = tello.DefaultAddr
		}
		if t.VideoPacketSize == 0 {
			t.VideoPacketSize = tello.DefaultVideoPacketSize
		}
		return tello.New(tello.Config{Addr: t.Addr, LocalAddr: t.LocalAddr, VideoPacketSize: int(t.VideoPacketSize)}), cfg, nil
	case *pb.DroneConfig_Virtual:
		if c.Virtual == nil {
			c.Virtual = &pb.VirtualConfig{}
		}
		v := c.Virtual
		p := virtual.DefaultParameters()
		if v.Model != nil {
			if params := v.Model.GetParameters(); params != nil {
				data, err := params.MarshalJSON()
				if err != nil {
					return nil, nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
				}
				decoder := json.NewDecoder(bytes.NewReader(data))
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&p); err != nil {
					return nil, nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
				}
			}
			if v.Model.Name != "" {
				p.Name = v.Model.Name
			}
			if v.Model.SemanticVersion != "" {
				p.SemanticVersion = v.Model.SemanticVersion
			}
		}
		model, err := virtual.NewSimpleModel(p)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		v.Model = virtualModel(p)
		if v.TelemetryInterval != nil && !v.TelemetryInterval.IsValid() || v.VideoInterval != nil && !v.VideoInterval.IsValid() {
			return nil, nil, ErrInvalidConfig
		}
		if v.TelemetryInterval == nil || v.TelemetryInterval.AsDuration() == 0 {
			v.TelemetryInterval = durationpb.New(100 * time.Millisecond)
		}
		if v.VideoInterval == nil || v.VideoInterval.AsDuration() == 0 {
			v.VideoInterval = durationpb.New(40 * time.Millisecond)
		}
		d, err := virtual.New(virtual.Config{Model: model, TelemetryInterval: v.TelemetryInterval.AsDuration(), VideoInterval: v.VideoInterval.AsDuration()})
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
		return d, cfg, nil
	default:
		return nil, nil, ErrInvalidConfig
	}
}
