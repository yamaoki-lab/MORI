package stream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/fleet"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
)

func openStream(t *testing.T, server *httptest.Server, path, generation, contentType string) *http.Response {
	t.Helper()
	client := *server.Client()
	client.Timeout = 8 * time.Second
	resp, err := client.Get(server.URL + path)
	if err != nil {
		t.Fatalf("配信のヘッダを受信できませんでした: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK || resp.Header.Get(GenerationHeader) != generation ||
		resp.Header.Get("Content-Type") != contentType || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("配信のレスポンスヘッダが正しくありません: %s, %v", resp.Status, resp.Header)
	}
	return resp
}

func readFrame(t *testing.T, r io.Reader) *pb.VideoFrame {
	t.Helper()
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil || size == 0 || size > 4<<20 {
		t.Fatalf("4 バイトのフレーム長が正しくありません: %d, %v", size, err)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		t.Fatalf("指定された長さの映像を受け取れませんでした: %v", err)
	}
	frame := &pb.VideoFrame{}
	if err := proto.Unmarshal(data, frame); err != nil {
		t.Fatalf("VideoFrame を復号できませんでした: %v", err)
	}
	return frame
}

func readEvent(t *testing.T, r *bufio.Reader) (*pb.Telemetry, []byte) {
	t.Helper()
	line, err := r.ReadBytes('\n')
	data, ok := bytes.CutPrefix(line, []byte("data: "))
	if err != nil || !ok {
		t.Fatalf("SSE の data 行を受け取れませんでした: %q, %v", line, err)
	}
	if end, err := r.ReadString('\n'); err != nil || end != "\n" {
		t.Fatalf("SSE のイベントが空行で区切られていません: %q, %v", end, err)
	}
	sample := &pb.Telemetry{}
	if err := protojson.Unmarshal(data, sample); err != nil {
		t.Fatalf("Telemetry の JSON を復号できませんでした: %v", err)
	}
	return sample, data
}

func expectEOF(t *testing.T, r io.Reader) {
	t.Helper()
	var b [1]byte
	if n, err := r.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("配信が EOF で終了しませんでした: %d, %v", n, err)
	}
}

func TestHTTPVirtual(t *testing.T) {
	h := New()
	f := fleet.New(fleet.Options{Prefix: "/custom/drones/prefix", SinkFor: h.SinkFor})
	server := httptest.NewServer(h.Handler(f))
	defer server.Close()
	defer f.Close()
	defer h.Close()
	d := createDrone(t, f, 20*time.Millisecond)
	tele := openStream(t, server, d.Endpoints.TelemetryPath, d.GenerationId, "text/event-stream")
	sample, data := readEvent(t, bufio.NewReader(tele.Body))
	var fields map[string]json.RawMessage
	var mono string
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if sample.GetReceiveMonoNs() <= 0 || sample.Attitude == nil || json.Unmarshal(fields["receiveMonoNs"], &mono) != nil {
		t.Fatalf("単調クロックの時刻が文字列の ProtoJSON を受け取れませんでした: %s", data)
	}
	video := openStream(t, server, d.Cameras[0].FramesPath, d.GenerationId, "application/octet-stream")
	first, second := readFrame(t, video.Body), readFrame(t, video.Body)
	if !first.Keyframe || !first.HasParameterSets || first.ReceiveMonoNs <= 0 || len(first.Data) == 0 ||
		second.FrameSeq != first.FrameSeq+1 || second.ReceiveMonoNs <= first.ReceiveMonoNs {
		t.Fatalf("連続する仮想機の映像が届きませんでした: seq %d, %d", first.FrameSeq, second.FrameSeq)
	}
	for _, path := range []string{"/drones/" + d.Id + "/telemetry", "/custom/drones/prefix/drones/unknown/telemetry",
		"/custom/drones/prefix/drones/" + d.Id + "/camera/unknown/frames", d.Cameras[0].WhepPath} {
		resp, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("未知の機体またはパスに 404 を返しませんでした: %s, %d", path, resp.StatusCode)
		}
	}
	resp, err := server.Client().Post(server.URL+d.Endpoints.TelemetryPath, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodGet {
		t.Fatalf("GET 以外を拒否しませんでした: %d", resp.StatusCode)
	}
}

func TestHTTPGeneration(t *testing.T) {
	h := New()
	f, ready := controlledFleet(t, h)
	server := httptest.NewServer(h.Handler(f))
	defer server.Close()
	defer f.Close()
	defer h.Close()
	d := createDrone(t, f, time.Second)
	camera, telePath := d.Cameras[0], d.Endpoints.TelemetryPath
	video := openStream(t, server, camera.FramesPath, d.GenerationId, "application/octet-stream")
	tele := openStream(t, server, telePath, d.GenerationId, "text/event-stream")
	source := <-ready
	full := bytes.Join([][]byte{testSPS, testPPS, testIDR}, nil)
	source.VideoAccessUnit(camera.Id, driver.AccessUnit{Data: full, Keyframe: true, HasParameterSets: true})
	source.Telemetry(rawSample(11))
	if frame := readFrame(t, video.Body); frame.FrameSeq != 1 {
		t.Fatalf("最初の世代のフレーム番号が 1 から始まりませんでした: %d", frame.FrameSeq)
	}
	teleBody := bufio.NewReader(tele.Body)
	if sample, _ := readEvent(t, teleBody); sample.ReceiveMonoNs != 11 {
		t.Fatalf("古い世代のサンプルが届きませんでした: %d", sample.ReceiveMonoNs)
	}
	updated, err := f.UpdateDroneConfig(d.Id, virtualConfig(2*time.Second))
	if err != nil || updated.GenerationId == d.GenerationId {
		t.Fatalf("機体の世代が変わりませんでした: %v", err)
	}
	expectEOF(t, video.Body)
	expectEOF(t, teleBody)

	video = openStream(t, server, camera.FramesPath, updated.GenerationId, "application/octet-stream")
	tele = openStream(t, server, telePath, updated.GenerationId, "text/event-stream")
	source = <-ready
	source.VideoAccessUnit(camera.Id, driver.AccessUnit{Data: testIDR, Keyframe: true})
	source.VideoAccessUnit(camera.Id, driver.AccessUnit{Data: full, Keyframe: true, HasParameterSets: true})
	source.Telemetry(rawSample(22))
	if frame := readFrame(t, video.Body); frame.FrameSeq != 2 || !bytes.Equal(frame.Data, full) {
		t.Fatalf("新しい世代に古い採番またはパラメータセットが残っています: %v", frame)
	}
	teleBody = bufio.NewReader(tele.Body)
	if sample, _ := readEvent(t, teleBody); sample.ReceiveMonoNs != 22 {
		t.Fatalf("新しい世代のサンプルが届きませんでした: %d", sample.ReceiveMonoNs)
	}
	if err := f.DeleteDrone(updated.Id); err != nil {
		t.Fatal(err)
	}
	expectEOF(t, video.Body)
	expectEOF(t, teleBody)
}

// slowRetirement は, 停止に時間がかかるドライバのように, release が閉じられるまで古い世代の終了処理を保持する.
type slowRetirement struct {
	*source
	release <-chan struct{}
}

func (s slowRetirement) EndGeneration() {
	<-s.release
	s.source.EndGeneration()
}

func TestHTTPReconnectDuringUpdate(t *testing.T) {
	h := New()
	release := make(chan struct{})
	f := fleet.New(fleet.Options{SinkFor: func(id, generation string) driver.Sink {
		return slowRetirement{h.SinkFor(id, generation).(*source), release}
	}})
	server := httptest.NewServer(h.Handler(f))
	defer server.Close()
	defer f.Close()
	defer h.Close()
	d := createDrone(t, f, time.Second)
	path := d.Endpoints.TelemetryPath
	old := openStream(t, server, path, d.GenerationId, "text/event-stream")
	updated := make(chan *pb.Drone, 1)
	go func() {
		next, err := f.UpdateDroneConfig(d.Id, virtualConfig(2*time.Second))
		if err != nil {
			t.Errorf("設定を変更できませんでした: %v", err)
		}
		updated <- next
	}()
	if _, err := io.Copy(io.Discard, old.Body); err != nil {
		t.Fatalf("古い世代の配信が EOF で終了しませんでした: %v", err)
	}
	resp, err := server.Client().Get(server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("世代の切り替え中に 503 を返しませんでした: %d", resp.StatusCode)
	}
	close(release)
	if next := <-updated; next != nil {
		openStream(t, server, path, next.GenerationId, "text/event-stream")
	}
}

type observedWriter struct {
	http.ResponseWriter
	before func()
	after  func(error)
}

func (w observedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w observedWriter) Write(p []byte) (int, error) {
	w.before()
	n, err := w.ResponseWriter.Write(p)
	w.after(err)
	return n, err
}

func TestHTTPSlowReader(t *testing.T) {
	h := New()
	f, ready := controlledFleet(t, h)
	handler := h.Handler(f)
	blocked, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "slow" {
			w = observedWriter{w, func() {
				select {
				case blocked <- struct{}{}:
				default:
				}
				<-release
			}, func(error) {}}
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	defer f.Close()
	defer h.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	d := createDrone(t, f, time.Second)
	camera := d.Cameras[0]
	slow := openStream(t, server, camera.FramesPath+"?slow", d.GenerationId, "application/octet-stream")
	fast := openStream(t, server, camera.FramesPath, d.GenerationId, "application/octet-stream")
	source := <-ready
	full := bytes.Join([][]byte{testSPS, testPPS, testIDR}, nil)
	key := driver.AccessUnit{Data: full, Keyframe: true, HasParameterSets: true}
	source.VideoAccessUnit(camera.Id, key)
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("遅い接続が書き込み待ちになりませんでした")
	}
	if first := readFrame(t, fast.Body); first.FrameSeq != 1 {
		t.Fatalf("別の接続の先頭フレームが届きませんでした: %v", first)
	}
	for i := range frameCapacity + 1 {
		source.VideoAccessUnit(camera.Id, driver.AccessUnit{Data: testP})
		if frame := readFrame(t, fast.Body); frame.FrameSeq != uint64(i+2) || frame.Discontinuity {
			t.Fatalf("別の接続が遅い接続の影響を受けました: %v", frame)
		}
	}
	source.VideoAccessUnit(camera.Id, key)
	close(release)
	first, resumed := readFrame(t, slow.Body), readFrame(t, slow.Body)
	if first.FrameSeq != 1 || resumed.FrameSeq != frameCapacity+3 || !resumed.Keyframe || !resumed.Discontinuity {
		t.Fatalf("遅い接続が次のキーフレームから再開しませんでした: %v, %v", first, resumed)
	}
}

func TestHTTPWriteDeadlineAndClose(t *testing.T) {
	h := New()
	f, ready := controlledFleet(t, h)
	handler := h.Handler(f)
	writing, result := make(chan struct{}, 1), make(chan error, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "blocked" {
			w = observedWriter{w, func() { writing <- struct{}{} }, func(err error) { result <- err }}
		}
		handler.ServeHTTP(w, r)
	}))
	server.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		if err := conn.(*net.TCPConn).SetWriteBuffer(4096); err != nil {
			t.Error(err)
		}
		return ctx
	}
	server.Start()
	defer server.Close()
	defer f.Close()
	d := createDrone(t, f, time.Second)
	camera := d.Cameras[0]
	resp := openStream(t, server, camera.FramesPath+"?blocked", d.GenerationId, "application/octet-stream")
	defer resp.Body.Close()
	idle := openStream(t, server, d.Endpoints.TelemetryPath, d.GenerationId, "text/event-stream")
	source := <-ready
	source.VideoAccessUnit(camera.Id, driver.AccessUnit{Data: make([]byte, 2<<20), Keyframe: true, HasParameterSets: true})
	select {
	case <-writing:
	case <-time.After(time.Second):
		t.Fatal("読み手が止まった接続への書き込みを始められませんでした")
	}
	closed := make(chan struct{})
	go func() {
		h.Close()
		close(closed)
	}()
	expectEOF(t, idle.Body)
	select {
	case <-closed:
		t.Fatal("Close が書き込みの終了より先に戻りました")
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Fatal("書き込み期限を過ぎても Close が戻りませんでした")
	}
	select {
	case err := <-result:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("期限切れで書き込みが終了しませんでした: %v", err)
		}
	default:
		t.Fatal("Close が戻った後も書き込みが残っています")
	}
}
