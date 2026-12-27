package stream

import (
	"context"

	"github.com/yamaoki-lab/MORI/dwr/fleet"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/telemetry"
)

func (s *source) Telemetry(raw *pb.RawTelemetry) {
	sample, err := telemetry.Convert(raw)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.latest = sample
	s.updated.notify()
}

// Telemetry は, 1 世代のテレメトリを読む購読. Next は単一の goroutine から呼ぶ.
type Telemetry struct {
	subscription
	previous *pb.Telemetry
}

// SubscribeTelemetry は, 機体の現在の世代を購読する.
func (h *Hub) SubscribeTelemetry(ctx context.Context, f *fleet.Fleet, id string) (*Telemetry, error) {
	_, sub, err := h.subscribe(ctx, f, id)
	if err != nil {
		return nil, err
	}
	return &Telemetry{subscription: sub}, nil
}

// GenerationID は, この購読が扱う世代 ID を返す.
func (t *Telemetry) GenerationID() string { return t.source.generation }

// Next は, 前回の呼び出しより新しい最新の 1 件を返す. 戻り値は変更してはならない.
func (t *Telemetry) Next(ctx context.Context) (*pb.Telemetry, error) {
	s := t.source
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if t.ended() {
			s.mu.Unlock()
			return nil, ErrClosed
		}
		if sample := s.latest; sample != t.previous {
			t.previous = sample
			s.mu.Unlock()
			return sample, nil
		}
		updated := s.updated.wait()
		s.mu.Unlock()
		if err := t.wait(ctx, updated); err != nil {
			return nil, err
		}
	}
}
