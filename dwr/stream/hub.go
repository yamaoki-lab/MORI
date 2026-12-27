// Package stream は, 機体の世代ごとに映像とテレメトリを配る.
package stream

import (
	"context"
	"errors"
	"sync"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/fleet"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

var (
	ErrClosed   = errors.New("stream: 配信を終了しました")
	ErrNotFound = errors.New("stream: 配信元が見つかりません")
)

// Hub は, 機体の世代ごとに購読を管理する. New で初期化する.
type Hub struct {
	mu      sync.Mutex
	sources map[string]*source
	done    chan struct{}
	http    sync.WaitGroup
}

type source struct {
	hub        *Hub
	generation string

	mu      sync.Mutex
	closed  bool
	latest  *pb.Telemetry
	updated signal
	cameras map[string]*camera
}

// New は, 空の配信元一覧を作る.
func New() *Hub {
	return &Hub{sources: make(map[string]*source), done: make(chan struct{})}
}

// SinkFor は, fleet.Options.SinkFor に渡す関数. 世代ごとに独立した配信元を作る.
func (h *Hub) SinkFor(_ string, generationID string) driver.Sink {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := &source{hub: h, generation: generationID, closed: h.sources == nil}
	if !s.closed {
		h.sources[generationID] = s
	}
	return s
}

// Close は, すべての世代の購読を終了させ, HTTP 配信の終了を待つ. 繰り返し呼んでもよい.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.sources != nil {
		close(h.done)
		for _, s := range h.sources {
			s.finish()
		}
		h.sources = nil
	}
	h.mu.Unlock()
	h.http.Wait()
}

func (s *source) EndGeneration() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	delete(s.hub.sources, s.generation)
	s.finish()
}

func (s *source) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.latest = nil
	s.updated.notify()
	for _, camera := range s.cameras {
		camera.updated.notify()
	}
	s.cameras = nil
}

func (s *source) Link(driver.LinkState) {}

type subscription struct {
	source *source
	done   <-chan struct{}
}

func (h *Hub) subscribe(ctx context.Context, f *fleet.Fleet, id string) (*pb.Drone, subscription, error) {
	drone, ready, done, err := f.StreamDrone(id)
	if err != nil {
		return nil, subscription{}, err
	}
	select {
	case <-ctx.Done():
		return nil, subscription{}, ctx.Err()
	case <-h.done:
		return nil, subscription{}, ErrClosed
	case <-done:
		return nil, subscription{}, fleet.ErrBusy
	case <-ready:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sources == nil {
		return nil, subscription{}, ErrClosed
	}
	s := h.sources[drone.GenerationId]
	if s == nil {
		// sink の準備が整った後に世代が終了した.
		return nil, subscription{}, fleet.ErrBusy
	}
	return drone, subscription{source: s, done: done}, nil
}

func (s subscription) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return s.source.closed
	}
}

func (s subscription) wait(ctx context.Context, updated <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return ErrClosed
	case <-updated:
		return nil
	}
}

// signal は, 更新待ちの購読者にまとめて通知する. source.mu を保持している間にのみ呼ぶ.
type signal struct{ ch chan struct{} }

func (s *signal) wait() <-chan struct{} {
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	return s.ch
}

func (s *signal) notify() {
	if s.ch != nil {
		close(s.ch)
		s.ch = nil
	}
}
