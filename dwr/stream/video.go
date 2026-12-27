package stream

import (
	"bytes"
	"context"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/fleet"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

// frameCapacity は, カメラごとに共有するリングの長さ. 30 fps で約 133 ms 分.
const frameCapacity = 4

type receivedFrame struct {
	au       driver.AccessUnit
	sequence uint64
	sps, pps []byte
}

type camera struct {
	sequence uint64
	recent   [frameCapacity]receivedFrame
	sps, pps []byte
	updated  signal
}

// camera は, source.mu を保持して呼ぶ.
func (s *source) camera(id string) *camera {
	if s.cameras == nil {
		s.cameras = make(map[string]*camera)
	}
	c := s.cameras[id]
	if c == nil {
		c = &camera{}
		s.cameras[id] = c
	}
	return c
}

func (s *source) VideoAccessUnit(id string, au driver.AccessUnit) {
	sps, pps := parameterSets(au.Data)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	c := s.camera(id)
	if sps != nil {
		c.sps = sps
	}
	if pps != nil {
		c.pps = pps
	}
	c.sequence++
	c.recent[c.sequence%frameCapacity] = receivedFrame{au: au, sequence: c.sequence, sps: c.sps, pps: c.pps}
	c.updated.notify()
}

// parameterSets は, Annex-B の SPS と PPS を見つけ, 開始コード付きでコピーする.
// 次のスライスが始まったら探索を終える.
func parameterSets(data []byte) (sps, pps []byte) {
	start := []byte{0, 0, 1}
	first := bytes.Index(data, start)
	if first < 0 {
		return nil, nil
	}
	for nal := data[first+len(start):]; len(nal) != 0; {
		kind := nal[0] & 0x1f
		if kind >= 1 && kind <= 5 {
			break
		}
		// nal[0] が空の NAL の後の開始コードである場合も, 次へ進む.
		next := bytes.Index(nal, start)
		end := len(nal)
		if next >= 0 {
			end = next
		}
		if kind == 7 || kind == 8 {
			config := append([]byte{0, 0, 0, 1}, bytes.TrimRight(nal[:end], "\x00")...)
			if kind == 7 {
				sps = config
			} else {
				pps = config
			}
		}
		if next < 0 {
			break
		}
		nal = nal[next+len(start):]
	}
	return sps, pps
}

// Frames は, 1 世代のカメラ映像を読む購読. Next は単一の goroutine から呼ぶ.
type Frames struct {
	subscription
	cameraID string
	next     uint64
	needKey  bool
	dropped  bool
}

// SubscribeFrames は, 機体の現在の世代を購読する. 最初に届く映像は購読開始後のキーフレーム.
func (h *Hub) SubscribeFrames(ctx context.Context, f *fleet.Fleet, id, cameraID string) (*Frames, error) {
	drone, sub, err := h.subscribe(ctx, f, id)
	if err != nil {
		return nil, err
	}
	for _, c := range drone.Cameras {
		if c.Id == cameraID {
			return sub.frames(cameraID)
		}
	}
	return nil, ErrNotFound
}

func (s subscription) frames(cameraID string) (*Frames, error) {
	s.source.mu.Lock()
	defer s.source.mu.Unlock()
	if s.ended() {
		return nil, ErrClosed
	}
	return &Frames{subscription: s, cameraID: cameraID, next: s.source.camera(cameraID).sequence + 1, needKey: true}, nil
}

// GenerationID は, この購読が扱う世代 ID を返す.
func (f *Frames) GenerationID() string { return f.source.generation }

// Done は, 購読している機体の世代が終了すると閉じる.
func (f *Frames) Done() <-chan struct{} { return f.done }

// RetryAtKeyframe は, 直前に読んだフレーム以降を, パラメータセットのあるキーフレームから読み直す.
// 直前のフレームを渡せなかった時に, Next と同じ goroutine から呼ぶ.
func (f *Frames) RetryAtKeyframe() {
	f.next--
	f.needKey = true
}

// Next は, 次のフレームを返す. 戻り値の Data は変更してはならない.
func (f *Frames) Next(ctx context.Context) (*pb.VideoFrame, error) {
	s := f.source
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if f.ended() {
			s.mu.Unlock()
			return nil, ErrClosed
		}
		c := s.camera(f.cameraID)
		if c.sequence >= frameCapacity && f.next <= c.sequence-frameCapacity {
			f.next = c.sequence - frameCapacity + 1
			f.needKey, f.dropped = true, true
		}
		for f.next <= c.sequence {
			frame := c.recent[f.next%frameCapacity]
			f.next++
			if f.needKey && (!frame.au.Keyframe || !frame.au.HasParameterSets && (frame.sps == nil || frame.pps == nil)) {
				continue
			}
			resuming, dropped := f.needKey, f.dropped
			f.needKey, f.dropped = false, false
			s.mu.Unlock()
			return frame.message(resuming, dropped), nil
		}
		updated := c.updated.wait()
		s.mu.Unlock()
		if err := f.wait(ctx, updated); err != nil {
			return nil, err
		}
	}
}

func (f receivedFrame) message(resuming, dropped bool) *pb.VideoFrame {
	data, hasSets := f.au.Data, f.au.HasParameterSets
	if resuming && !hasSets {
		data = make([]byte, 0, len(f.sps)+len(f.pps)+len(data))
		data = append(data, f.sps...)
		data = append(data, f.pps...)
		data = append(data, f.au.Data...)
		hasSets = true
	}
	return &pb.VideoFrame{
		FrameSeq:         f.sequence,
		ReceiveMonoNs:    int64(f.au.ReceivedAt),
		Keyframe:         f.au.Keyframe,
		HasParameterSets: hasSets,
		Discontinuity:    f.au.Discontinuity || dropped,
		Data:             data,
	}
}
