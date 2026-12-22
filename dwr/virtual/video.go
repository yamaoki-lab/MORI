package virtual

import (
	"bytes"
	_ "embed"
	"errors"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/h264"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

const cameraID = "front"

// h264/testdata のテストパターンと同じ映像. go:embed は他のパッケージのファイルを参照できないので複製する.
//
//go:embed testdata/single_slice.h264
var videoStream []byte

func loadFrames() ([]driver.AccessUnit, error) {
	s := h264.NewSplitter(0)
	frames := s.Push(videoStream, 0)
	frames = append(frames, s.Flush()...)
	if len(frames) == 0 || !frames[0].Keyframe || !frames[0].HasParameterSets {
		return nil, errors.New("virtual: 埋め込まれた映像の先頭が正しくありません")
	}
	return frames, nil
}

func sendFrame(sink driver.Sink, frame driver.AccessUnit) {
	// 最初のフレームは SPS, PPS, IDR を持ち, ループの境界でもそこから復号を始められる.
	frame.ReceivedAt = monotime.Now()
	frame.Data = bytes.Clone(frame.Data)
	sink.VideoAccessUnit(cameraID, frame)
}
