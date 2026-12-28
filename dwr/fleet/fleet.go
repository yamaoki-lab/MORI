// Package fleet は, 稼働中の機体を管理し, ドライバと制御ループを割り当てる.
package fleet

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/yamaoki-lab/MORI/dwr/control"
	"github.com/yamaoki-lab/MORI/dwr/driver"
	pb "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

var (
	ErrNotFound = errors.New("fleet: 機体が見つかりません")
	ErrCapacity = errors.New("fleet: このドライバの機体数の上限に達しました")
	ErrFlight   = errors.New("fleet: 機体が地上にあることを確認できません")
	ErrClosed   = errors.New("fleet: 停止しています")
	ErrBusy     = errors.New("fleet: 機体の変更処理中です")
)

const (
	connecting = pb.ConnectionState_CONNECTION_STATE_CONNECTING
	connected  = pb.ConnectionState_CONNECTION_STATE_CONNECTED
	lost       = pb.ConnectionState_CONNECTION_STATE_LOST
	grounded   = pb.FlightState_FLIGHT_STATE_GROUNDED
	takingOff  = pb.FlightState_FLIGHT_STATE_TAKING_OFF
	flying     = pb.FlightState_FLIGHT_STATE_FLYING
	landing    = pb.FlightState_FLIGHT_STATE_LANDING
	stopped    = pb.FlightState_FLIGHT_STATE_STOPPED
)

// Options は, Fleet の設定. SinkFor は D1 で個々の機体のサンプルを受け渡すための任意の関数.
// 返す Sink は driver.Sink の決まりに従う. EndGeneration() を持つ場合は, 最後のドライバが停止した後に呼ぶ.
// Prefix はストリームのマウント先 (例: "/dwr").
type Options struct {
	Prefix  string
	SinkFor func(id, generationID string) driver.Sink
}

// Fleet は, 1 プロセスの稼働中の機体を保持する. 各操作は並行して呼べる.
type Fleet struct {
	mu       sync.Mutex
	options  Options
	entries  map[string]*aircraft
	sequence uint64
	closed   bool
	watchers map[chan *pb.WatchDronesResponse]struct{}
	build    func(*pb.DroneConfig) (driver.Driver, *pb.DroneConfig, error)
}

type aircraft struct {
	fleet                                 *Fleet
	state                                 *pb.Drone // fleet.mu で保護する. 外へはコピーを渡す.
	sequence                              uint64
	driver                                driver.Driver
	control                               *control.Controller
	ctx                                   context.Context
	cancel                                context.CancelFunc
	done, wake, sinkReady                 chan struct{}
	closing, sdkReady, linkUp, restarting bool
	linkClosed                            bool
	leaseWake                             chan struct{}
	leaseExpires                          time.Time
	pending                               *leaseRequest
	normal, override                      rcSlot
	reconnectAt                           time.Time
	flightStarted                         monotime.Time
	flightEpoch                           uint64
	possibleFlight                        bool
	takeoffFinished, airborneObserved     bool
	stoppedCheck                          func(*pb.Telemetry) bool
	operations                            sync.WaitGroup
	estimators                            []estimator // source 順.
	sink                                  driver.Sink // 接続 goroutine が初期化した後は変更しない.
}

// New は, 空の機体一覧を作る.
func New(options Options) *Fleet {
	return &Fleet{options: options, entries: make(map[string]*aircraft), watchers: make(map[chan *pb.WatchDronesResponse]struct{}), build: buildDriver}
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (f *Fleet) newAircraft(id, name string, seq uint64, d driver.Driver, cfg *pb.DroneConfig) *aircraft {
	ctx, cancel := context.WithCancel(context.Background())
	base := strings.TrimRight(f.options.Prefix, "/") + "/drones/" + id
	state := &pb.Drone{Id: id, GenerationId: newUUID(), DisplayName: name, Config: cfg, ConnectionState: connecting, FlightState: grounded,
		Endpoints:  &pb.Endpoints{TelemetryPath: base + "/telemetry"},
		LocalFrame: &pb.LocalFrame{HorizontalReference: "初期の機首方位"},
	}
	if driverID(cfg) == "tello" {
		state.LocalFrame.HorizontalReference = "電源投入時の機首方位"
		state.LocalFrame.HorizontalDrift = true
	}
	for _, c := range d.Cameras() {
		path := base + "/camera/" + c.ID
		state.Cameras = append(state.Cameras, &pb.Camera{Id: c.ID, Codec: c.Codec, FramesPath: path + "/frames", WhepPath: path + "/whep"})
	}
	return &aircraft{fleet: f, state: state, sequence: seq, driver: d, control: control.New(d, nil), ctx: ctx, cancel: cancel, done: make(chan struct{}), sinkReady: make(chan struct{}), wake: make(chan struct{}, 1), leaseWake: make(chan struct{}, 1)}
}

// CreateDrone は, 機体を追加して接続を開始する. 接続の完了は待たない.
func (f *Fleet) CreateDrone(cfg *pb.DroneConfig, displayName string) (*pb.Drone, error) {
	d, normalized, err := f.build(cfg)
	if err != nil {
		return nil, err
	}
	kind := driverID(normalized)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, ErrClosed
	}
	if kind == "tello" {
		for _, e := range f.entries {
			if driverID(e.state.Config) == kind {
				return nil, ErrCapacity
			}
		}
	}
	f.sequence++
	id := fmt.Sprintf("%s-%d", kind, f.sequence)
	e := f.newAircraft(id, displayName, f.sequence, d, normalized)
	f.entries[id] = e
	f.changed(e)
	go e.run()
	return e.snapshot(), nil
}

func (e *aircraft) snapshot() *pb.Drone {
	d := proto.CloneOf(e.state)
	if d.Lease != nil {
		d.Lease.LeaseId = ""
	}
	return d
}

func (f *Fleet) lookup(id string) (*aircraft, error) {
	if f.closed {
		return nil, ErrClosed
	}
	e := f.entries[id]
	if e == nil {
		return nil, ErrNotFound
	}
	if e.closing {
		return nil, ErrBusy
	}
	return e, nil
}

// GetDrone は, 指定した機体の現在の状態を返す.
func (f *Fleet) GetDrone(id string) (*pb.Drone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return nil, err
	}
	return e.snapshot(), nil
}

// StreamDrone は, 配信用の機体情報と, Sink の準備と世代の終了を通知するチャネルを返す.
func (f *Fleet) StreamDrone(id string) (drone *pb.Drone, ready, done <-chan struct{}, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.lookup(id)
	if err != nil {
		return nil, nil, nil, err
	}
	return e.snapshot(), e.sinkReady, e.ctx.Done(), nil
}

func (f *Fleet) ordered() []*aircraft {
	entries := make([]*aircraft, 0, len(f.entries))
	for _, e := range f.entries {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b *aircraft) int {
		if a.sequence < b.sequence {
			return -1
		}
		if a.sequence > b.sequence {
			return 1
		}
		return 0
	})
	return entries
}

// ListDrones は, 作成順にすべての機体を返す.
func (f *Fleet) ListDrones() []*pb.Drone {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.droneSnapshots()
}

// droneSnapshots は, fleet.mu を保持したまま機体の公開状態を作成順にコピーする.
func (f *Fleet) droneSnapshots() []*pb.Drone {
	var out []*pb.Drone
	for _, e := range f.ordered() {
		out = append(out, e.snapshot())
	}
	return out
}

// DeleteDrone は, 地上の機体を取り除き, ドライバの終了を待つ.
func (f *Fleet) DeleteDrone(id string) error {
	f.mu.Lock()
	e, err := f.lookup(id)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	if e.state.FlightState != grounded {
		f.mu.Unlock()
		return ErrFlight
	}
	e.closing = true
	e.cancel()
	f.mu.Unlock()
	<-e.done
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.entries, id)
	f.publish(&pb.WatchDronesResponse{Event: &pb.WatchDronesResponse_RemovedId{RemovedId: id}})
	return nil
}

// UpdateDroneConfig は, 地上の機体の設定を置き換えて再接続する. ID は保ったまま, 世代 ID を更新する.
func (f *Fleet) UpdateDroneConfig(id string, cfg *pb.DroneConfig) (*pb.Drone, error) {
	d, normalized, err := f.build(cfg)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	e, err := f.lookup(id)
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	if driverID(e.state.Config) != driverID(normalized) {
		f.mu.Unlock()
		return nil, ErrInvalidConfig
	}
	if proto.Equal(e.state.Config, normalized) {
		state := e.snapshot()
		f.mu.Unlock()
		return state, nil
	}
	if e.state.FlightState != grounded {
		f.mu.Unlock()
		return nil, ErrFlight
	}
	e.closing = true
	e.cancel()
	f.mu.Unlock()
	<-e.done
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, ErrClosed
	}
	replacement := f.newAircraft(id, e.state.DisplayName, e.sequence, d, normalized)
	replacement.state.MapRevisionId = e.state.MapRevisionId
	f.entries[id] = replacement
	f.changed(replacement)
	go replacement.run()
	return replacement.snapshot(), nil
}

// Close は, すべての機体と監視を止める. 機体の着陸は呼び出し側が先に行う.
func (f *Fleet) Close() {
	f.mu.Lock()
	f.closed = true
	entries := f.ordered()
	for _, e := range entries {
		e.closing = true
		e.cancel()
	}
	for ch := range f.watchers {
		close(ch)
		delete(f.watchers, ch)
	}
	f.mu.Unlock()
	for _, e := range entries {
		<-e.done
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.entries)
}

// WatchDrones は, 初期一覧を 1 件の snapshot として送り, その後は変更を送る. 読み手が滞留したらチャネルを閉じるので再度監視する.
// 呼び出し側は, 監視を終える時に返された関数を呼ぶ.
func (f *Fleet) WatchDrones() (<-chan *pb.WatchDronesResponse, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan *pb.WatchDronesResponse, 1+256)
	if f.closed {
		close(ch)
		return ch, func() {}
	}
	snapshot := &pb.DroneSnapshot{Drones: f.droneSnapshots()}
	ch <- &pb.WatchDronesResponse{Event: &pb.WatchDronesResponse_Snapshot{Snapshot: snapshot}}
	f.watchers[ch] = struct{}{}
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.watchers[ch]; ok {
			delete(f.watchers, ch)
			close(ch)
		}
	}
}

func droneEvent(state *pb.Drone) *pb.WatchDronesResponse {
	return &pb.WatchDronesResponse{Event: &pb.WatchDronesResponse_Drone{Drone: state}}
}
func (f *Fleet) changed(e *aircraft) { f.publish(droneEvent(e.snapshot())) }
func (f *Fleet) publish(event *pb.WatchDronesResponse) {
	for ch := range f.watchers {
		select {
		case ch <- proto.CloneOf(event):
		default:
			close(ch)
			delete(f.watchers, ch)
		}
	}
}
