package fleet

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/tello"
	"github.com/yamaoki-lab/MORI/dwr/virtual"
)

func virtualConfig() *pb.DroneConfig {
	return &pb.DroneConfig{Driver: &pb.DroneConfig_Virtual{Virtual: &pb.VirtualConfig{}}}
}
func telloConfig() *pb.DroneConfig {
	return &pb.DroneConfig{Driver: &pb.DroneConfig_Tello{Tello: &pb.TelloConfig{}}}
}

func TestDriverTypes(t *testing.T) {
	types := ListDriverTypes()
	if len(types) != 2 || types[0].DriverId != "tello" || types[0].MaxDrones != 1 || types[1].DriverId != "virtual" || types[1].MaxDrones != 0 {
		t.Fatalf("ドライバの一覧が %v でした", types)
	}
	for _, cfg := range []*pb.DroneConfig{telloConfig(), virtualConfig()} {
		d, normalized, err := buildDriver(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if proto.Equal(cfg, normalized) {
			t.Fatal("既定の設定が補われませんでした")
		}
		switch driverID(cfg) {
		case "tello":
			if _, ok := d.(*tello.Driver); !ok || !proto.Equal(normalized, types[0].DefaultConfig) {
				t.Fatal("Tello の構築結果が正しくありません")
			}
		case "virtual":
			if _, ok := d.(*virtual.Driver); !ok || !proto.Equal(normalized, types[1].DefaultConfig) {
				t.Fatal("仮想機の構築結果が正しくありません")
			}
		}
	}
}

func TestVirtualConfig(t *testing.T) {
	cfg := virtualConfig()
	v := cfg.GetVirtual()
	v.Model = &pb.MotionModel{Parameters: &structpb.Struct{Fields: map[string]*structpb.Value{"horizontal_speed_mps": structpb.NewNumberValue(2)}}}
	v.TelemetryInterval = durationpb.New(50 * time.Millisecond)
	_, normalized, err := buildDriver(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := normalized.GetVirtual().Model; got.Name != virtual.ModelName || got.Parameters.Fields["horizontal_speed_mps"].GetNumberValue() != 2 || got.Parameters.Fields["velocity_tau_s"].GetNumberValue() != virtual.DefaultParameters().VelocityTauS {
		t.Fatalf("運動モデルの設定が %v でした", got)
	}
	v.Model.SemanticVersion = "0.0.0"
	if _, _, err := buildDriver(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("未知のモデルの結果は %v でした", err)
	}
	v.Model.SemanticVersion = virtual.ModelSemanticVersion
	v.Model.Parameters.Fields["unknown"] = structpb.NewNumberValue(1)
	if _, _, err := buildDriver(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("未知のパラメータの結果は %v でした", err)
	}
	delete(v.Model.Parameters.Fields, "unknown")
	v.VideoInterval = &durationpb.Duration{Seconds: 1, Nanos: -1000000000}
	if _, _, err := buildDriver(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("不正な間隔の結果は %v でした", err)
	}
	v.VideoInterval = durationpb.New(-time.Second)
	if _, _, err := buildDriver(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("負の間隔の結果は %v でした", err)
	}
}
