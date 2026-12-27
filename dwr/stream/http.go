package stream

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/yamaoki-lab/MORI/dwr/fleet"
)

// GenerationHeader は, レスポンス内の全サンプルが属する機体の世代 ID を示す.
const GenerationHeader = "Dwr-Generation-Id"

const writeTimeout = 2 * time.Second

// Handler は, Fleet が公開するフレームとテレメトリの GET パスを処理する.
// マウント時は, Fleet が公開するパスをリクエストから取り除かない.
func (h *Hub) Handler(f *fleet.Fleet) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// プレフィックスを含むパスを, 機体が公開したパスと完全一致で照合する.
		i := strings.LastIndex(r.URL.Path, "/drones/")
		if i < 0 {
			http.Error(w, "配信先が見つかりません", http.StatusNotFound)
			return
		}
		parts := strings.Split(r.URL.Path[i+len("/drones/"):], "/")
		if len(parts) != 2 && len(parts) != 4 {
			http.Error(w, "配信先が見つかりません", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "GET を使用してください", http.StatusMethodNotAllowed)
			return
		}
		h.mu.Lock()
		if h.sources == nil {
			h.mu.Unlock()
			http.Error(w, "配信を終了しました", http.StatusServiceUnavailable)
			return
		}
		h.http.Add(1)
		h.mu.Unlock()
		defer h.http.Done()

		ctx := r.Context()
		drone, sub, err := h.subscribe(ctx, f, parts[0])
		if err != nil {
			// 世代の切り替え中も機体は存在しているため, 404 は未知の機体に対してのみ返す.
			if errors.Is(err, fleet.ErrNotFound) {
				http.Error(w, "配信先が見つかりません", http.StatusNotFound)
			} else {
				http.Error(w, "現在は配信できません", http.StatusServiceUnavailable)
			}
			return
		}
		if len(parts) == 2 && r.URL.Path == drone.GetEndpoints().GetTelemetryPath() {
			t := &Telemetry{subscription: sub}
			serveStream(ctx, w, sub, "text/event-stream", t.event)
			return
		}
		for _, camera := range drone.Cameras {
			if r.URL.Path == camera.FramesPath {
				frames, err := sub.frames(camera.Id)
				if err == nil {
					serveStream(ctx, w, sub, "application/octet-stream", frames.record)
					return
				}
				break
			}
		}
		http.Error(w, "配信先が見つかりません", http.StatusNotFound)
	})
}

func (f *Frames) record(ctx context.Context) ([]byte, error) {
	frame, err := f.Next(ctx)
	if err != nil {
		return nil, err
	}
	size := proto.Size(frame)
	if uint64(size) > math.MaxUint32 {
		return nil, errors.New("stream: フレームのメッセージが大きすぎます")
	}
	data, err := proto.MarshalOptions{}.MarshalAppend(make([]byte, 4, 4+size), frame)
	if err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint32(data, uint32(len(data)-4))
	return data, nil
}

func (t *Telemetry) event(ctx context.Context) ([]byte, error) {
	sample, err := t.Next(ctx)
	if err != nil {
		return nil, err
	}
	data, err := protojson.MarshalOptions{}.MarshalAppend([]byte("data: "), sample)
	if err != nil {
		return nil, err
	}
	return append(data, '\n', '\n'), nil
}

func serveStream(ctx context.Context, w http.ResponseWriter, sub subscription, contentType string, next func(context.Context) ([]byte, error)) {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		http.Error(w, "書き込みの期限を設定できません", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(GenerationHeader, sub.source.generation)
	if !flush(rc) {
		return
	}
	for {
		data, err := next(ctx)
		if err != nil {
			return
		}
		if err := rc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
			return
		}
		if _, err := w.Write(data); err != nil || !flush(rc) {
			return
		}
	}
}

// flush は, 次のサンプルを待つ間は書き込み期限を解除する.
func flush(rc *http.ResponseController) bool {
	return rc.Flush() == nil && rc.SetWriteDeadline(time.Time{}) == nil
}
