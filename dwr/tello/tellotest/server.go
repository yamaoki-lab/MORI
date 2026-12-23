// Package tellotest は, 実機の代わりに SDK のコマンドへ応答する, テスト用の偽の Tello を提供する.
package tellotest

import (
	"bytes"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Server は, 偽の Tello. 実機と同じく, "command" を受け取るまで他のコマンドには応答しない.
type Server struct {
	conn   *net.UDPConn
	stream *net.UDPConn // 状態と映像を送る. コマンドとは別のポートになる.
	done   chan struct{}

	mu       sync.Mutex
	client   netip.AddrPort
	sdk      bool
	flying   bool
	received []string
	replies  map[string][]string
}

// NewServer は, 空いているポートで待ち受ける Server を返す. テストが終わると止まる.
func NewServer(t testing.TB) *Server {
	t.Helper()
	conn, stream := listen(t), listen(t)
	s := &Server{conn: conn, stream: stream, done: make(chan struct{}), replies: map[string][]string{}}
	go s.serve()
	t.Cleanup(func() {
		conn.Close()
		stream.Close()
		<-s.done
	})
	return s
}

func listen(t testing.TB) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// Addr は, コマンドを受け取るアドレスを返す.
func (s *Server) Addr() string {
	return s.conn.LocalAddr().String()
}

// Script は, 次以降の cmd への応答を順に決める. 空文字列の回は, コマンドが届かなかったものとして何もしない.
// 使い切った後は, 実機をまねた応答に戻る.
func (s *Server) Script(cmd string, replies ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies[cmd] = replies
}

// Send は, 最後にコマンドを送ってきた相手へ reply を送る. 遅れて届く応答をまねる時に使う.
func (s *Server) Send(reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conn.WriteToUDPAddrPort([]byte(reply), s.client)
}

// SendState は, 状態の文字列 state を to へ 1 回送る. 実機と違い, "command" を受け取る前でも, 呼んだ時にだけ送る.
func (s *Server) SendState(t testing.TB, to net.Addr, state string) {
	t.Helper()
	if _, err := s.stream.WriteTo([]byte(state), to); err != nil {
		t.Fatal(err)
	}
}

// SendVideo は, H.264 の Annex-B のバイト列 video を to へ 1 回送る. NAL ユニットごとに, packetSize バイトずつのパケットに分ける.
// SendState と同じく, "streamon" を受け取る前でも, 呼んだ時にだけ送る.
func (s *Server) SendVideo(t testing.TB, to net.Addr, video []byte, packetSize int) {
	t.Helper()
	for _, nal := range bytes.Split(video, []byte{0, 0, 1})[1:] {
		nal = slices.Concat([]byte{0, 0, 0, 1}, bytes.TrimRight(nal, "\x00"))
		for packet := range slices.Chunk(nal, packetSize) {
			if _, err := s.stream.WriteTo(packet, to); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Flying は, 離陸しているかどうかを返す.
func (s *Server) Flying() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flying
}

// Received は, 受け取ったコマンドを順に返す. 応答しなかったものも含む.
func (s *Server) Received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.received)
}

// Wait は, cmd を合計で n 回受け取るまで待つ. 5 秒で届かなければテストを失敗させる.
func (s *Server) Wait(t testing.TB, cmd string, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		got := 0
		for _, c := range s.Received() {
			if c == cmd {
				got++
			}
		}
		if got >= n {
			return
		}
	}
	t.Fatalf("%q が %d 回届きませんでした. 届いたもの: %q", cmd, n, s.Received())
}

func (s *Server) serve() {
	defer close(s.done)
	buf := make([]byte, 1500)
	for {
		n, from, err := s.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.client = from
		if reply := s.handle(string(buf[:n])); reply != "" {
			s.conn.WriteToUDPAddrPort([]byte(reply), from)
		}
		s.mu.Unlock()
	}
}

// handle は, cmd への応答を返す. 応答しない時は空文字列を返す.
func (s *Server) handle(cmd string) string {
	s.received = append(s.received, cmd)
	if script := s.replies[cmd]; len(script) > 0 {
		s.replies[cmd] = script[1:]
		if cmd == "command" && strings.TrimSpace(script[0]) == "ok" {
			s.sdk = true
		}
		return script[0]
	}
	if cmd == "command" {
		s.sdk = true
		return "ok"
	}
	if !s.sdk || strings.HasPrefix(cmd, "rc ") {
		return ""
	}
	switch cmd {
	case "streamon":
		return "ok"
	case "takeoff", "land":
		if s.flying == (cmd == "takeoff") {
			return "error"
		}
		s.flying = !s.flying
		return "ok"
	case "emergency":
		s.flying = false
		return "ok"
	default:
		return "unknown command: " + cmd
	}
}
