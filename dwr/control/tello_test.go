package control

import (
	"context"
	"testing"
	"time"

	"github.com/yamaoki-lab/MORI/dwr/driver"
	"github.com/yamaoki-lab/MORI/dwr/tello"
	"github.com/yamaoki-lab/MORI/dwr/tello/tellotest"
)

// TestTelloControl は, UDP で実際に送信し, 着陸の最初のパケットが失われても再送で着陸できることを確かめる.
func TestTelloControl(t *testing.T) {
	s := tellotest.NewServer(t)
	d := tello.New(tello.Config{Addr: s.Addr(), StateAddr: "127.0.0.1:0", VideoAddr: "127.0.0.1:0"})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := d.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	c := newController(d, nil, testTTL, testResend, testLand, testEmergency)
	defer c.Stop()
	if err := c.Takeoff(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.SendRC(driver.RC{Forward: 0.5}); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "rc 0 50 0 0", 1)
	s.Script("land", "")
	land, err := c.BeginLand(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "land", 2)
	observeGround(t, c)
	if err := <-land; err != nil {
		t.Fatal(err)
	}
	if s.Flying() {
		t.Fatal("機体が飛行中です")
	}
	s.Wait(t, "land", 2)
	if err := c.Emergency(); err != nil {
		t.Fatal(err)
	}
	s.Wait(t, "emergency", emergencyCount)
}
