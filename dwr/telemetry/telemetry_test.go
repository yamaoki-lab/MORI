package telemetry

import (
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

func TestConvertDWR(t *testing.T) {
	src := &dronev1alpha1.Telemetry{
		ReceiveMonoNs:  1, // 使われず, raw の受信時刻で上書きされる.
		Velocity:       &dronev1alpha1.Vector3{X: 0.5, Y: -0.25, Z: 0},
		BatteryPercent: proto.Uint32(87),
	}
	payload, err := proto.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Convert(Raw(FormatDWR, 42, payload))
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	want := proto.CloneOf(src)
	want.ReceiveMonoNs = 42
	if !proto.Equal(got, want) {
		t.Errorf("Convert = %v, want %v", got, want)
	}
}

func TestConvertUnknownFormat(t *testing.T) {
	_, err := Convert(Raw(Format{Name: "dwr.telemetry", SchemaVersion: 999}, 0, nil))
	var unknown *UnknownFormatError
	if !errors.As(err, &unknown) {
		t.Fatalf("Convert のエラーが %v でした. 期待するエラーは *UnknownFormatError です", err)
	}
	if got, want := unknown.Format.String(), "dwr.telemetry/v999"; got != want {
		t.Errorf("format = %q, want %q", got, want)
	}
}

func TestConvertBrokenPayload(t *testing.T) {
	if _, err := Convert(Raw(FormatDWR, 0, []byte{0xff})); err == nil {
		t.Error("壊れた payload の Convert が成功してしまいました")
	}
}

func TestRegisterTwicePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("登録済みの形式に対する register が panic しませんでした")
		}
	}()
	register(FormatDWR, nil)
}
