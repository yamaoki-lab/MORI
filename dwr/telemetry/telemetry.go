// Package telemetry は, 機体が送ってきたままの状態 (RawTelemetry) を, 統一した項目と SI の単位の状態 (Telemetry) へ変換する.
//
// 記録には RawTelemetry を残し, 変換は読む時に行う. 変換関数を直せば, 過去の記録も直した変換で読める.
// 変換関数は payload の形式 (名前とスキーマのバージョン) ごとに 1 つ持つ. 同じドライバでも, 仕様の違う形式には別の名前を付ける.
// 形式を足す時は, このパッケージに形式ごとのファイル (format_<名前>.go) を足し, その init で register を呼ぶ.
package telemetry

import (
	"fmt"

	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

// Format は, RawTelemetry の payload の形式.
type Format struct {
	// Name は, 形式の名前 (例: "tello.state").
	Name string
	// SchemaVersion は, 形式のスキーマのバージョン. 形式そのものが変わった時に上げ, 変換関数の不具合を直す時には上げない.
	SchemaVersion uint32
}

// String は, "<名前>/v<スキーマのバージョン>" の形で返す.
func (f Format) String() string {
	return fmt.Sprintf("%s/v%d", f.Name, f.SchemaVersion)
}

// convertFunc は, payload を Telemetry へ変換する. 受信時刻は Convert が入れるので, 設定しなくてよい.
type convertFunc func(payload []byte) (*dronev1alpha1.Telemetry, error)

// converters は, 形式ごとの変換関数. init の中でだけ書き込むので, 読む側に排他制御は要らない.
var converters = map[Format]convertFunc{}

// register は, 形式 f の変換関数を登録する. 形式ごとのファイルの init から呼ぶ.
func register(f Format, convert convertFunc) {
	if _, ok := converters[f]; ok {
		panic("telemetry: 形式が二重に登録されました: " + f.String())
	}
	converters[f] = convert
}

// UnknownFormatError は, 変換関数の無い形式を変換しようとした時のエラー.
type UnknownFormatError struct {
	Format Format
}

func (e *UnknownFormatError) Error() string {
	return "telemetry: 不明な形式です: " + e.Format.String()
}

// Raw は, 時刻 receivedAt に受け取った形式 f の payload から RawTelemetry を作る.
func Raw(f Format, receivedAt monotime.Time, payload []byte) *dronev1alpha1.RawTelemetry {
	return &dronev1alpha1.RawTelemetry{
		ReceiveMonoNs: int64(receivedAt),
		Format:        f.Name,
		SchemaVersion: f.SchemaVersion,
		Payload:       payload,
	}
}

// Convert は, raw を統一した項目と SI の単位の Telemetry へ変換する. 受信時刻は raw のものを引き継ぐ.
// 形式に変換関数が無ければ *UnknownFormatError を返す.
func Convert(raw *dronev1alpha1.RawTelemetry) (*dronev1alpha1.Telemetry, error) {
	f := Format{Name: raw.GetFormat(), SchemaVersion: raw.GetSchemaVersion()}
	convert, ok := converters[f]
	if !ok {
		return nil, &UnknownFormatError{Format: f}
	}
	t, err := convert(raw.GetPayload())
	if err != nil {
		return nil, fmt.Errorf("telemetry: %s の変換に失敗しました: %w", f, err)
	}
	t.ReceiveMonoNs = raw.GetReceiveMonoNs()
	return t, nil
}
