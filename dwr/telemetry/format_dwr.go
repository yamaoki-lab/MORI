package telemetry

import (
	"google.golang.org/protobuf/proto"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

// FormatDWR は, payload が Telemetry を Protobuf でシリアライズしたバイト列である形式.
// 仮想機のように, 初めから統一した項目と単位で状態を作れるドライバが使う. payload の中の受信時刻は使わない.
var FormatDWR = Format{Name: "dwr.telemetry", SchemaVersion: 1}

func init() {
	register(FormatDWR, func(payload []byte) (*dronev1alpha1.Telemetry, error) {
		t := &dronev1alpha1.Telemetry{}
		if err := proto.Unmarshal(payload, t); err != nil {
			return nil, err
		}
		return t, nil
	})
}
