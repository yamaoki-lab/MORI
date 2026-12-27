package whep

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/fleet"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/h264"
	"github.com/yamaoki-lab/MORI/dwr/stream"
)

func videoConfig(interval time.Duration) *pb.DroneConfig {
	return &pb.DroneConfig{Driver: &pb.DroneConfig_Virtual{Virtual: &pb.VirtualConfig{VideoInterval: durationpb.New(interval)}}}
}

type testRig struct {
	fleet *fleet.Fleet
	hub   *stream.Hub
	whep  *Server
	http  *httptest.Server
	drone *pb.Drone
	path  string
}

func setup(t *testing.T, interval time.Duration, wrap func(driver.Sink) driver.Sink) *testRig {
	t.Helper()
	h := stream.New()
	f := fleet.New(fleet.Options{Prefix: "/custom/drones/whep", SinkFor: func(id, generation string) driver.Sink {
		s := h.SinkFor(id, generation)
		if wrap != nil {
			return wrap(s)
		}
		return s
	}})
	w := New(f, h)
	s := httptest.NewServer(w)
	t.Cleanup(h.Close)
	t.Cleanup(f.Close)
	t.Cleanup(s.Close)
	t.Cleanup(w.Close)
	d, err := f.CreateDrone(videoConfig(interval), "test")
	if err != nil {
		t.Fatal(err)
	}
	return &testRig{f, h, w, s, d, d.Cameras[0].WhepPath}
}

func (r *testRig) request(t *testing.T, method, path, media, body string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, r.http.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", media)
	resp, err := r.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type testClient struct {
	pc    *webrtc.PeerConnection
	offer string
	track chan *webrtc.TrackRemote
}

func newClient(t *testing.T, kinds ...webrtc.RTPCodecType) *testClient {
	t.Helper()
	var settings webrtc.SettingEngine
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(net.IP.IsLoopback)
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.GracefulClose() })
	c := &testClient{pc: pc, track: make(chan *webrtc.TrackRemote, 1)}
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { c.track <- track })
	for _, kind := range kinds {
		if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	done := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("受信側の候補が揃いませんでした")
	}
	c.offer = pc.LocalDescription().SDP
	return c
}

func (r *testRig) open(t *testing.T, c *testClient, generation string, applyAnswer bool) (string, *viewer) {
	t.Helper()
	resp := r.request(t, http.MethodPost, r.path, sdpType, c.offer)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	location := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Content-Type") != sdpType ||
		resp.Header.Get(stream.GenerationHeader) != generation || !strings.HasPrefix(location, r.path+"/") {
		t.Fatalf("WHEP の応答が不正です: %d, %v, %s", resp.StatusCode, resp.Header, body)
	}
	answer := string(body)
	if !strings.Contains(answer, "a=ice-lite") || !strings.Contains(answer, "a=sendonly") ||
		!strings.Contains(answer, "a=candidate:") || !strings.Contains(answer, "a=end-of-candidates") ||
		strings.Contains(answer, "typ srflx") || strings.Contains(answer, "typ relay") {
		t.Fatalf("ローカル候補を含む送信専用の SDP が返りませんでした: %q", answer)
	}
	r.whep.mu.Lock()
	v := r.whep.active[location]
	r.whep.mu.Unlock()
	if v == nil {
		t.Fatal("作成応答を返した接続が登録されていませんでした")
	}
	if applyAnswer {
		if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
			t.Fatal(err)
		}
	}
	return location, v
}

func (c *testClient) remoteTrack(t *testing.T) *webrtc.TrackRemote {
	t.Helper()
	select {
	case track := <-c.track:
		if track.Codec().MimeType != webrtc.MimeTypeH264 {
			t.Fatalf("受信したコーデックが H.264 ではありません: %v", track.Codec())
		}
		return track
	case <-time.After(5 * time.Second):
		t.Fatal("映像トラックを受信できませんでした")
		return nil
	}
}

func fixture(t *testing.T) []driver.AccessUnit {
	t.Helper()
	data, err := os.ReadFile("../virtual/testdata/single_slice.h264")
	if err != nil {
		t.Fatal(err)
	}
	p := h264.NewSplitter(0)
	out := append(p.Push(data, 0), p.Flush()...)
	if len(out) < 2 || !out[0].Keyframe || out[1].Keyframe {
		t.Fatal("試験映像にキーフレームと差分フレームがありません")
	}
	return out
}

func receive(t *testing.T, track *webrtc.TrackRemote, rx *codecs.H264Packet) ([]byte, uint32) {
	t.Helper()
	if err := track.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var data []byte
	var ts uint32
	for i := 0; ; i++ {
		pkt, _, err := track.ReadRTP()
		if err != nil {
			t.Fatalf("RTP でフレームを受信できませんでした: %v", err)
		}
		if i == 0 {
			ts = pkt.Timestamp
		}
		if pkt.Timestamp != ts {
			t.Fatal("フレームの途中で RTP 時刻が変わりました")
		}
		nal, err := rx.Unmarshal(pkt.Payload)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, nal...)
		if pkt.Marker {
			return data, ts
		}
	}
}

func TestVirtualH264(t *testing.T) {
	r := setup(t, 20*time.Millisecond, nil)
	want := fixture(t)
	// 機体の配信が進んでから視聴を開始する.
	sub, err := r.hub.SubscribeFrames(t.Context(), r.fleet, r.drone.Id, "front")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		if _, err := sub.Next(ctx); err != nil {
			t.Fatal(err)
		}
	}
	c := newClient(t, webrtc.RTPCodecTypeVideo)
	location, v := r.open(t, c, r.drone.GenerationId, true)
	track := c.remoteTrack(t)
	var rx codecs.H264Packet
	first, _ := receive(t, track, &rx)
	index := slices.IndexFunc(want, func(f driver.AccessUnit) bool { return f.Keyframe && bytes.Equal(f.Data, first) })
	if index < 0 {
		t.Fatalf("途中参加の最初のフレームが, 元の仮想機体のキーフレームと一致しません: %d バイト", len(first))
	}
	second, _ := receive(t, track, &rx)
	if expected := want[(index+1)%len(want)].Data; !bytes.Equal(expected, second) {
		t.Fatalf("途中参加の次のフレームが元の仮想機体の映像と異なります: %d / %d バイト", len(second), len(expected))
	}
	if resp := r.request(t, http.MethodPatch, location, "application/trickle-ice-sdpfrag", ""); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH を拒否しませんでした: %d", resp.StatusCode)
	}
	if resp := r.request(t, http.MethodDelete, location, "", ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE の結果は %d でした", resp.StatusCode)
	}
	select {
	case <-v.done:
	default:
		t.Fatal("DELETE がセッションの終了を待ちませんでした")
	}
	assertEnded(t, v)
	if resp := r.request(t, http.MethodDelete, location, "", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("削除した接続に 404 を返しませんでした: %d", resp.StatusCode)
	}
}

func assertEnded(t *testing.T, v *viewer) {
	t.Helper()
	select {
	case <-v.done:
	case <-time.After(8 * time.Second):
		t.Fatal("視聴セッションが終了しませんでした")
	}
	if got := v.pc.ConnectionState(); got != webrtc.PeerConnectionStateClosed {
		t.Fatalf("終了した接続の状態が %v でした", got)
	}
}

type blockedRetirement struct {
	driver.Sink
	release <-chan struct{}
}

func (s blockedRetirement) EndGeneration() {
	<-s.release
	s.Sink.(interface{ EndGeneration() }).EndGeneration()
}

func TestGenerationChangeAndDelete(t *testing.T) {
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	r := setup(t, 15*time.Millisecond, func(s driver.Sink) driver.Sink { return blockedRetirement{s, release} })
	defer unblock()
	c := newClient(t, webrtc.RTPCodecTypeVideo)
	_, active := r.open(t, c, r.drone.GenerationId, true)
	c.remoteTrack(t)
	pending := newClient(t, webrtc.RTPCodecTypeVideo)
	_, halfOpen := r.open(t, pending, r.drone.GenerationId, false)
	updated := make(chan *pb.Drone, 1)
	go func() {
		next, err := r.fleet.UpdateDroneConfig(r.drone.Id, videoConfig(20*time.Millisecond))
		if err != nil {
			t.Errorf("設定を更新できませんでした: %v", err)
		}
		updated <- next
	}()
	assertEnded(t, active)
	assertEnded(t, halfOpen)
	if resp := r.request(t, http.MethodPost, r.path, sdpType, c.offer); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("世代交代中の応答が %d でした", resp.StatusCode)
	}
	unblock()
	select {
	case next := <-updated:
		if next == nil || next.GenerationId == r.drone.GenerationId {
			t.Fatal("世代が更新されませんでした")
		}
		c = newClient(t, webrtc.RTPCodecTypeVideo)
		_, active = r.open(t, c, next.GenerationId, true)
		c.remoteTrack(t)
	case <-time.After(5 * time.Second):
		t.Fatal("機体の設定更新が終わりませんでした")
	}
	if err := r.fleet.DeleteDrone(r.drone.Id); err != nil {
		t.Fatal(err)
	}
	assertEnded(t, active)
	if resp := r.request(t, http.MethodPost, r.path, sdpType, c.offer); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("削除済みの機体に 404 を返しませんでした: %d", resp.StatusCode)
	}
}

func TestViewerDisconnectAndServerClose(t *testing.T) {
	r := setup(t, 15*time.Millisecond, nil)
	c := newClient(t, webrtc.RTPCodecTypeVideo)
	loc, abandoned := r.open(t, c, r.drone.GenerationId, true)
	c.remoteTrack(t)
	if err := c.pc.GracefulClose(); err != nil {
		t.Fatal(err)
	}
	assertEnded(t, abandoned)
	if resp := r.request(t, http.MethodDelete, loc, "", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("切断した視聴者のセッションが残りました: %d", resp.StatusCode)
	}

	c = newClient(t, webrtc.RTPCodecTypeVideo)
	_, active := r.open(t, c, r.drone.GenerationId, true)
	c.remoteTrack(t)
	c = newClient(t, webrtc.RTPCodecTypeVideo)
	_, halfOpen := r.open(t, c, r.drone.GenerationId, false)
	r.whep.Close()
	for _, v := range []*viewer{active, halfOpen} {
		select {
		case <-v.done:
		default:
			t.Fatal("Close が視聴セッションの終了を待ちませんでした")
		}
		assertEnded(t, v)
	}
	if resp := r.request(t, http.MethodPost, r.path, sdpType, c.offer); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Close 後に新しい接続を拒否しませんでした: %d", resp.StatusCode)
	}
}

func TestWHEPRequestErrors(t *testing.T) {
	r := setup(t, time.Second, nil)
	audio := newClient(t, webrtc.RTPCodecTypeAudio)
	video := newClient(t, webrtc.RTPCodecTypeVideo)
	both := newClient(t, webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio)
	for _, tt := range []struct {
		method, path, media, body string
		status                    int
	}{
		{http.MethodGet, r.path, "", "", 405},
		{http.MethodPost, r.path, "text/plain", "offer", 415},
		{http.MethodPost, r.path, sdpType, strings.Repeat("x", offerLimit+1), 413},
		{http.MethodPost, r.path, sdpType, "壊れた SDP", 400},
		{http.MethodPost, r.path, sdpType, audio.offer, 400},
		{http.MethodPost, r.path, sdpType, strings.ReplaceAll(video.offer, "packetization-mode=1", "packetization-mode=0"), 400},
		{http.MethodPost, r.path, sdpType, strings.Replace(video.offer, "a=recvonly", "a=sendonly", 1), 400},
		{http.MethodPost, r.path, sdpType, strings.Replace(video.offer, "a=recvonly", "a=inactive", 1), 400},
		{http.MethodPost, r.path, sdpType, both.offer, 400},
		{http.MethodPost, "/drones/" + r.drone.Id + "/camera/front/whep", sdpType, "", 404},
		{http.MethodPost, strings.Replace(r.path, "/camera/front/", "/camera/unknown/", 1), sdpType, "", 404},
	} {
		if resp := r.request(t, tt.method, tt.path, tt.media, tt.body); resp.StatusCode != tt.status {
			t.Errorf("%s %s の応答が %d でした. 期待値は %d です", tt.method, tt.path, resp.StatusCode, tt.status)
		}
	}
	r.whep.mu.Lock()
	defer r.whep.mu.Unlock()
	if len(r.whep.active) != 0 {
		t.Fatal("リクエストを拒否した後に視聴セッションが残りました")
	}
}

func TestICEConsentLoss(t *testing.T) {
	r := setup(t, 15*time.Millisecond, nil)
	c := newClient(t, webrtc.RTPCodecTypeVideo)
	// ブラウザがローカル候補を SDP で公開しない場合も, 視聴側からの接続確認でつながる.
	c.offer = strings.Join(slices.DeleteFunc(strings.Split(c.offer, "\r\n"), func(line string) bool {
		return strings.HasPrefix(line, "a=candidate:")
	}), "\r\n")
	loc, v := r.open(t, c, r.drone.GenerationId, true)
	c.remoteTrack(t)
	// PeerConnection の終了通知を送らず, 視聴側の ICE ソケットを閉じる.
	if err := c.pc.SCTP().Transport().ICETransport().Stop(); err != nil {
		t.Fatal(err)
	}
	assertEnded(t, v)
	if resp := r.request(t, http.MethodDelete, loc, "", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("ICE の通信が途絶えた後もセッションが残りました: %d", resp.StatusCode)
	}
}

func TestViewerNeverConnects(t *testing.T) {
	v := &viewer{ctx: t.Context(), connected: make(chan struct{}, 1)}
	if v.waitConnected(nil, time.Millisecond) {
		t.Fatal("一度も接続していない視聴者が接続済みとして扱われました")
	}
}

func TestLANAddresses(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": true, "10.0.0.1": true, "172.16.0.1": true, "169.254.0.1": true, "::1": true, "fd00::1": true, "fe80::1": true,
		"192.0.2.1": false, "2001:db8::1": false,
	} {
		if got := lanIP(net.ParseIP(addr)); got != want {
			t.Errorf("lanIP(%s) の結果は %v でした. 期待値は %v です", addr, got, want)
		}
	}
}
