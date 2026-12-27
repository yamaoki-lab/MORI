package whep

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/yamaoki-lab/MORI/dwr/stream"
)

const connectTimeout = 10 * time.Second

var errOffer = errors.New("whep: SDP オファーに受信可能な H.264 がありません")

// 受信側が Baseline の H.264 を受け取り, FU-A を扱えるように交渉する.
var h264Codec = webrtc.RTPCodecCapability{
	MimeType: webrtc.MimeTypeH264, ClockRate: h264Clock,
	SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
}

type peerAPI struct {
	*webrtc.API
}

func newPeerAPI() *peerAPI {
	var settings webrtc.SettingEngine
	settings.SetLite(true)
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(lanIP)
	settings.SetRemoteIPFilter(lanIP)
	settings.SetICETimeouts(5*time.Second, 5*time.Second, time.Second)
	var codecs webrtc.MediaEngine
	_ = codecs.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: h264Codec, PayloadType: 102}, webrtc.RTPCodecTypeVideo)
	return &peerAPI{webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(&codecs))}
}

// LAN に閉じ, サーバから外部候補を探しに行かない. ICE Lite では視聴側が接続確認を開始する.
func lanIP(ip net.IP) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

type viewer struct {
	pc        *webrtc.PeerConnection
	track     *webrtc.TrackLocalStaticRTP
	sender    *webrtc.RTPSender
	ctx       context.Context
	cancel    context.CancelFunc
	connected chan struct{}
	done      chan struct{}
	keyframe  atomic.Bool
}

func (a *peerAPI) answer(ctx, lifetime context.Context, offer string) (*viewer, string, error) {
	desc := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}
	sdp, err := desc.Unmarshal()
	if err != nil || len(sdp.MediaDescriptions) != 1 || sdp.MediaDescriptions[0].MediaName.Media != "video" {
		return nil, "", errOffer
	}
	media := sdp.MediaDescriptions[0]
	if _, inactive := media.Attribute("inactive"); inactive {
		return nil, "", errOffer
	}
	if _, sendonly := media.Attribute("sendonly"); sendonly {
		return nil, "", errOffer
	}
	pc, err := a.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, "", err
	}
	v := &viewer{pc: pc, connected: make(chan struct{}, 1), done: make(chan struct{})}
	v.ctx, v.cancel = context.WithCancel(lifetime)
	answer, err := v.negotiate(ctx, desc)
	if err != nil {
		v.close()
		return nil, "", err
	}
	return v, answer, nil
}

func (v *viewer) negotiate(ctx context.Context, offer webrtc.SessionDescription) (string, error) {
	v.pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			select {
			case v.connected <- struct{}{}:
			default:
			}
		case webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			v.cancel()
		}
	})
	var err error
	v.track, err = webrtc.NewTrackLocalStaticRTP(h264Codec, "video", "dwr")
	if err != nil {
		return "", err
	}
	tx, err := v.pc.AddTransceiverFromTrack(v.track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		return "", err
	}
	v.sender = tx.Sender()
	if err := v.pc.SetRemoteDescription(offer); err != nil {
		return "", errOffer
	}
	packetized := slices.DeleteFunc(v.sender.GetParameters().Codecs, func(codec webrtc.RTPCodecParameters) bool {
		return !slices.ContainsFunc(strings.Split(codec.SDPFmtpLine, ";"), func(param string) bool {
			return strings.TrimSpace(param) == "packetization-mode=1"
		})
	})
	if len(packetized) == 0 || tx.SetCodecPreferences(packetized) != nil {
		return "", errOffer
	}
	answer, err := v.pc.CreateAnswer(nil)
	if err != nil {
		return "", errOffer
	}
	gathered := webrtc.GatheringCompletePromise(v.pc)
	if err := v.pc.SetLocalDescription(answer); err != nil {
		return "", err
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return v.pc.LocalDescription().SDP, nil
}

func (v *viewer) close() {
	v.cancel()
	_ = v.pc.GracefulClose()
}

func (v *viewer) waitConnected(generation <-chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-v.connected:
		return true
	case <-timer.C:
	case <-v.ctx.Done():
	case <-generation:
	}
	return false
}

func (v *viewer) serve(frames *stream.Frames) {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		// ブロックされた書き込みも終了するように, RTP の書き込み側とは別にソケットを閉じる.
		<-v.ctx.Done()
		v.close()
	}()
	defer func() {
		v.cancel()
		<-closed
	}()
	if !v.waitConnected(frames.Done(), connectTimeout) {
		return
	}
	rtcpDone := make(chan struct{})
	go func() {
		defer close(rtcpDone)
		for {
			packets, _, err := v.sender.ReadRTCP()
			if err != nil {
				return
			}
			for _, packet := range packets {
				if _, ok := packet.(*rtcp.PictureLossIndication); ok {
					v.keyframe.Store(true)
				}
			}
		}
	}()
	v.sendFrames(frames, v.track.WriteRTP)
	v.cancel()
	<-rtcpDone
}

func (v *viewer) sendFrames(frames *stream.Frames, write func(*rtp.Packet) error) {
	p := packetizer{sequence: rtp.NewRandomSequencer().NextSequenceNumber(), offset: rand.Uint32()}
	for {
		frame, err := frames.Next(v.ctx)
		if err != nil {
			return
		}
		// PLI や欠落の後は, 復号を再開できるフレームを待つ. 機体には何も送らない.
		if (v.keyframe.Swap(false) || frame.Discontinuity) && (!frame.Keyframe || !frame.HasParameterSets) {
			frames.RetryAtKeyframe()
			continue
		}
		if err := p.writeFrame(frame.Data, frame.ReceiveMonoNs, write); err != nil {
			return
		}
	}
}
