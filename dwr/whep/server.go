// Package whep は, カメラの H.264 映像を LAN の視聴者に WebRTC で配信する.
package whep

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/fleet"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/stream"
)

const (
	sdpType          = "application/sdp"
	offerLimit       = 64 << 10
	signalingTimeout = 5 * time.Second
)

// Server は, Fleet が公開する WHEP パスと, その配下の視聴セッションを処理する.
type Server struct {
	fleet *fleet.Fleet
	hub   *stream.Hub
	api   *peerAPI

	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	active map[string]*viewer
	work   sync.WaitGroup
}

// New は, WHEP の http.Handler を作る. Fleet が公開したパス全体を渡す.
func New(f *fleet.Fleet, h *stream.Hub) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{fleet: f, hub: h, api: newPeerAPI(), ctx: ctx, cancel: cancel, active: make(map[string]*viewer)}
}

// Close は, 受け付けを終了し, 視聴セッションとネゴシエーションを閉じて終了を待つ.
func (s *Server) Close() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.work.Wait()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	endpoint := path[:strings.LastIndex(path, "/")+1]
	if strings.HasSuffix(endpoint, "/whep/") {
		s.serveSession(w, r)
		return
	}
	parts := strings.Split(path, "/")
	n := len(parts)
	if n < 6 || parts[n-5] != "drones" || parts[n-3] != "camera" || parts[n-1] != "whep" {
		notFound(w)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST を使用してください", http.StatusMethodNotAllowed)
		return
	}
	s.post(w, r, parts[n-4])
}

func (s *Server) serveSession(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	v := s.active[r.URL.Path]
	s.mu.Unlock()
	if v == nil {
		notFound(w)
		return
	}
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		http.Error(w, "DELETE を使用してください", http.StatusMethodNotAllowed)
		return
	}
	v.cancel()
	<-v.done
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) post(w http.ResponseWriter, r *http.Request, droneID string) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != sdpType {
		http.Error(w, "Content-Type に application/sdp を指定してください", http.StatusUnsupportedMediaType)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(signalingTimeout))
	offer, err := io.ReadAll(http.MaxBytesReader(w, r.Body, offerLimit))
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "SDP が大きすぎます", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "SDP を読み取れませんでした", http.StatusBadRequest)
		}
		return
	}

	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		unavailable(w)
		return
	}
	s.work.Add(1)
	s.mu.Unlock()
	defer s.work.Done()

	ctx, cancel := context.WithTimeout(r.Context(), signalingTimeout)
	defer cancel()
	unlink := context.AfterFunc(s.ctx, cancel)
	defer unlink()
	frames, err := s.subscribe(ctx, r.URL.Path, droneID)
	if err != nil {
		if errors.Is(err, fleet.ErrNotFound) || errors.Is(err, stream.ErrNotFound) {
			notFound(w)
		} else {
			unavailable(w)
		}
		return
	}
	v, answer, err := s.api.answer(ctx, s.ctx, string(offer))
	if err != nil {
		if errors.Is(err, errOffer) {
			http.Error(w, "受信可能な H.264 の SDP オファーを指定してください", http.StatusBadRequest)
		} else {
			unavailable(w)
		}
		return
	}

	resource := "/" + rand.Text()
	location := r.URL.Path + resource
	s.mu.Lock()
	s.active[location] = v
	s.work.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.work.Done()
		v.serve(frames)
		s.mu.Lock()
		delete(s.active, location)
		close(v.done)
		s.mu.Unlock()
	}()

	_ = rc.SetWriteDeadline(time.Now().Add(signalingTimeout))
	defer rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", sdpType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", r.URL.EscapedPath()+resource)
	w.Header().Set(stream.GenerationHeader, frames.GenerationID())
	w.WriteHeader(http.StatusCreated)
	// アンサーを受け取れなかった視聴者は接続せず, serve がそのセッションを終了する.
	_, _ = io.WriteString(w, answer)
}

func (s *Server) subscribe(ctx context.Context, path, droneID string) (*stream.Frames, error) {
	drone, err := s.fleet.GetDrone(droneID)
	if err != nil {
		return nil, err
	}
	for _, c := range drone.Cameras {
		if path != c.WhepPath || c.Codec != pb.VideoCodec_VIDEO_CODEC_H264 {
			continue
		}
		frames, err := s.hub.SubscribeFrames(ctx, s.fleet, droneID, c.Id)
		if err == nil && frames.GenerationID() != drone.GenerationId {
			return nil, fleet.ErrBusy
		}
		return frames, err
	}
	return nil, stream.ErrNotFound
}

func unavailable(w http.ResponseWriter) {
	http.Error(w, "現在は配信できません", http.StatusServiceUnavailable)
}

func notFound(w http.ResponseWriter) {
	http.Error(w, "配信先が見つかりません", http.StatusNotFound)
}
