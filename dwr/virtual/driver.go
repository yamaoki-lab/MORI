package virtual

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	dronev1alpha1 "github.com/yamaoki-lab/MORI/dwr/gen/dwr/drone/v1alpha1"
	"github.com/yamaoki-lab/MORI/dwr/monotime"
)

// Config は, 仮想機のドライバの設定.
type Config struct {
	// Model は, 運動モデル. nil なら DefaultParameters の SimpleModel を使う.
	// New に渡したモデルはドライバが専有する.
	Model Model
	// TelemetryInterval と VideoInterval は送出間隔. 0 ならそれぞれ 100 ms と 40 ms.
	TelemetryInterval time.Duration
	VideoInterval     time.Duration
}

var (
	// ErrNotStarted は, Start していない時や Stop 中に命令した時のエラー.
	ErrNotStarted = errors.New("virtual: 機体とつながっていません")
	// ErrStarted は, すでに Start している時のエラー.
	ErrStarted = errors.New("virtual: すでにつながっています")
	// ErrSuperseded は, 命令が着陸または緊急停止によって中断された時のエラー.
	ErrSuperseded = errors.New("virtual: 着陸または緊急停止が割り込みました")
)

// Driver は, 1 台の仮想機を実時間で進める. メソッドは並行して呼べる.
// Stop から再度 Start するまで運動の時刻は進まない.
type Driver struct {
	cfg    Config
	model  Model
	frames []driver.AccessUnit

	mu               sync.Mutex
	session          *session
	updatedAt        time.Time
	updatedMono      monotime.Time
	pending          *commandWait
	telemetryEnabled bool
}

type session struct {
	stop, done, ready chan struct{}
	stopping          bool // Driver.mu で保護する.
}

type commandWait struct {
	phase Phase
	done  chan struct{}
	err   error // done を閉じる前に設定する.
}

var _ driver.Driver = (*Driver)(nil)

// New は, まだ稼働していない仮想機を作る.
func New(cfg Config) (*Driver, error) {
	if cfg.TelemetryInterval < 0 || cfg.VideoInterval < 0 {
		return nil, errors.New("virtual: 送出間隔が正しくありません")
	}
	if cfg.TelemetryInterval == 0 {
		cfg.TelemetryInterval = 100 * time.Millisecond
	}
	if cfg.VideoInterval == 0 {
		cfg.VideoInterval = 40 * time.Millisecond
	}
	if cfg.Model == nil {
		m, err := NewSimpleModel(DefaultParameters())
		if err != nil {
			return nil, err
		}
		cfg.Model = m
	}
	frames, err := loadFrames()
	if err != nil {
		return nil, err
	}
	return &Driver{cfg: cfg, model: cfg.Model, frames: frames, updatedMono: monotime.Now()}, nil
}

// Cameras は, driver.Driver を実装する.
func (d *Driver) Cameras() []driver.Camera {
	return []driver.Camera{{ID: cameraID, Codec: dronev1alpha1.VideoCodec_VIDEO_CODEC_H264}}
}

// Start は, driver.Driver を実装する. LinkUp を通知してから戻る.
func (d *Driver) Start(ctx context.Context, sink driver.Sink) error {
	d.mu.Lock()
	if err := ctx.Err(); err != nil {
		d.mu.Unlock()
		return err
	}
	if d.session != nil {
		d.mu.Unlock()
		return ErrStarted
	}
	s := &session{stop: make(chan struct{}), done: make(chan struct{}), ready: make(chan struct{})}
	d.session, d.updatedAt, d.updatedMono, d.telemetryEnabled = s, time.Now(), monotime.Now(), true
	go d.run(s, sink)
	d.mu.Unlock()
	<-s.ready
	return nil
}

// Stop は, driver.Driver を実装する. 進行中の命令と送出処理を終わらせる.
func (d *Driver) Stop() error {
	d.mu.Lock()
	s := d.session
	if s == nil {
		d.mu.Unlock()
		return nil
	}
	if !s.stopping {
		d.advance()
		s.stopping = true
		d.finish(ErrNotStarted)
		close(s.stop)
	}
	d.mu.Unlock()
	<-s.done
	d.mu.Lock()
	if d.session == s {
		d.session = nil
	}
	d.mu.Unlock()
	return nil
}

// Snapshot は, 時刻付きの機体中心の真の状態. At はテレメトリと同じ単調時計の値.
type Snapshot struct {
	At monotime.Time
	State
}

// State は, 現在の機体中心の真の状態とその時刻を返す. テレメトリとは独立に比較用の軌跡を取得できる.
func (d *Driver) State() Snapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running() {
		d.advance()
	}
	return Snapshot{At: d.updatedMono, State: d.model.State()}
}

// ModelInfo は, 運動モデルの識別情報を返す.
func (d *Driver) ModelInfo() ModelInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.model.Info()
}

// SetTelemetryEnabled は, 稼働中のテレメトリの送出を止めたり再開したりする.
// 次の送出時刻に LinkLost または LinkUp を通知する. 命令の受付と運動は継続する.
func (d *Driver) SetTelemetryEnabled(enabled bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running() {
		return ErrNotStarted
	}
	d.telemetryEnabled = enabled
	return nil
}

// Takeoff は, 離陸を命じ, 上昇が終わったら戻る. ctx が終了した場合も, 受け付けた離陸は継続する.
func (d *Driver) Takeoff(ctx context.Context) error {
	return d.command(ctx, TakingOff, d.model.Takeoff)
}

// Land は, 着陸を命じ, 接地してモータが停止したら戻る. 降下中の再送では同じ着陸の完了を待つ.
func (d *Driver) Land(ctx context.Context) error {
	return d.command(ctx, Landing, d.model.Land)
}

func (d *Driver) command(ctx context.Context, phase Phase, send func() error) error {
	d.mu.Lock()
	if !d.running() {
		d.mu.Unlock()
		return fmt.Errorf("%w: %w", driver.ErrNotSent, ErrNotStarted)
	}
	d.advance()
	if err := ctx.Err(); err != nil {
		d.mu.Unlock()
		return fmt.Errorf("%w: %w", driver.ErrNotSent, err)
	}
	p := d.pending
	if phase != Landing || p == nil || p.phase != Landing {
		if err := send(); err != nil {
			d.mu.Unlock()
			return err
		}
		d.finish(ErrSuperseded)
		p = &commandWait{phase: phase, done: make(chan struct{})}
		d.pending = p
		d.completeCommand()
	}
	d.mu.Unlock()
	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Emergency は, driver.Driver を実装する. 他の命令の応答を待たずにモータを停止する.
func (d *Driver) Emergency() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running() {
		return ErrNotStarted
	}
	d.advance()
	d.model.Emergency()
	d.finish(ErrSuperseded)
	return nil
}

// SendRC は, driver.Driver を実装する.
func (d *Driver) SendRC(rc driver.RC) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running() {
		return ErrNotStarted
	}
	d.advance()
	d.model.SetRC(rc.Clamp())
	return nil
}

// running, advance, finish, completeCommand は, mu をロックした状態で呼ぶ.
func (d *Driver) running() bool { return d.session != nil && !d.session.stopping }

func (d *Driver) advance() {
	now := time.Now()
	d.updatedMono = monotime.Now()
	d.model.Step(now.Sub(d.updatedAt))
	d.updatedAt = now
	d.completeCommand()
}

func (d *Driver) finish(err error) {
	if p := d.pending; p != nil {
		p.err = err
		close(p.done)
		d.pending = nil
	}
}

func (d *Driver) completeCommand() {
	p := d.pending
	if p == nil {
		return
	}
	state := d.model.State()
	if state.Phase == p.phase {
		return
	}
	if p.phase == TakingOff && state.Phase == Flying || p.phase == Landing && state.Phase == Grounded && !state.MotorsOn {
		d.finish(nil)
	} else {
		d.finish(ErrFlightState)
	}
}

func (d *Driver) run(s *session, sink driver.Sink) {
	defer close(s.done)
	tel := time.NewTicker(d.cfg.TelemetryInterval)
	defer tel.Stop()
	video := time.NewTicker(d.cfg.VideoInterval)
	defer video.Stop()
	up := true
	if sink != nil {
		sink.Link(driver.LinkUp)
	}
	close(s.ready)
	frame := 0
	for {
		select {
		case <-s.stop:
			return
		case <-tel.C:
			d.mu.Lock()
			if s.stopping {
				d.mu.Unlock()
				return
			}
			d.advance()
			state, at, enabled := d.model.State(), d.updatedMono, d.telemetryEnabled
			d.mu.Unlock()
			if sink == nil {
				continue
			}
			if enabled != up {
				up = enabled
				if up {
					sink.Link(driver.LinkUp)
				} else {
					sink.Link(driver.LinkLost)
				}
			}
			if enabled {
				sendTelemetry(sink, state, at)
			}
		case <-video.C:
			if sink != nil {
				sendFrame(sink, d.frames[frame])
				frame = (frame + 1) % len(d.frames)
			}
		}
	}
}
