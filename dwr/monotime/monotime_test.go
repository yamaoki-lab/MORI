package monotime

import (
	"testing"
	"time"
)

func TestNowIncreases(t *testing.T) {
	a := Now()
	// 続けて読むと同じ値になりうるので, 時計の分解能より長く待つ.
	time.Sleep(time.Millisecond)
	b := Now()
	if b <= a {
		t.Fatalf("Now の値が増えませんでした: %d の次が %d です", a, b)
	}
}

func TestWallAt(t *testing.T) {
	wall := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	p := Pair{Mono: 5 * Time(time.Second), Wall: wall}

	got := p.WallAt(7*Time(time.Second) + Time(250*time.Millisecond))
	want := wall.Add(2250 * time.Millisecond)
	if !got.Equal(want) {
		t.Errorf("組より後の WallAt が %v でした. 期待値は %v です", got, want)
	}

	got = p.WallAt(4 * Time(time.Second))
	want = wall.Add(-time.Second)
	if !got.Equal(want) {
		t.Errorf("組より前の WallAt が %v でした. 期待値は %v です", got, want)
	}
}

func TestNowPairHasNoMonotonicReading(t *testing.T) {
	p := NowPair()
	// Round(0) で単調時計の読みを外していれば, 同じ壁時計の時刻との == が成り立つ.
	if p.Wall != p.Wall.Round(0) {
		t.Errorf("NowPair().Wall に単調時計の読みが残っています")
	}
}
