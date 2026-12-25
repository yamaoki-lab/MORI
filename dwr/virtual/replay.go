package virtual

import (
	"errors"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
)

// RCSample は, 再生開始からの経過時刻における RC の値.
type RCSample struct {
	At time.Duration
	RC driver.RC
}

// StateSample は, 再生開始からの経過時刻における真の状態.
type StateSample struct {
	At    time.Duration
	State State
}

// ReplayRC は, 現在の model に時刻の昇順で RC を与え, 各時刻の状態を返す.
// 離陸済みの軌跡を再現する場合は, 呼び出し側が先に model を離陸させる.
// RC は次のサンプルまで保持する. model 自体も最後のサンプルの時刻まで進む.
func ReplayRC(model Model, samples []RCSample) ([]StateSample, error) {
	var last time.Duration
	for _, sample := range samples {
		if sample.At < last {
			return nil, errors.New("virtual: RC の時刻が昇順ではありません")
		}
		last = sample.At
	}
	last = 0
	out := make([]StateSample, 0, len(samples))
	for _, sample := range samples {
		model.Step(sample.At - last)
		model.SetRC(sample.RC)
		out = append(out, StateSample{sample.At, model.State()})
		last = sample.At
	}
	return out, nil
}
