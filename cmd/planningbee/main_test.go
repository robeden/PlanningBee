package main

import (
	"fmt"
	"testing"
	"time"
)

func TestNextRun(t *testing.T) {
	loc, _ := time.LoadLocation("America/Chicago")
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, loc) }
	for _, tc := range []struct{ now, want time.Time }{
		{at(1, 6, 30), at(1, 8, 0)},
		{at(1, 8, 0), at(1, 9, 0)},
		{at(1, 8, 0).Add(time.Second), at(1, 9, 0)},
		{at(1, 19, 59), at(1, 20, 0)},
		{at(1, 20, 0), at(2, 8, 0)},
		{at(1, 23, 30), at(2, 8, 0)},
	} {
		if got := nextRun(tc.now); !got.Equal(tc.want) {
			t.Errorf("nextRun(%v) = %v, want %v", tc.now, got, tc.want)
		}
	}
}

func TestLiveSet(t *testing.T) {
	managed := []string{"Gym", "Sanctuary Front North"}
	got, err := liveSet([]string{"Gym"}, managed)
	if err != nil || fmt.Sprint(got) != "map[Gym:true]" {
		t.Fatalf("got %v, %v", got, err)
	}
	got, err = liveSet([]string{"all"}, managed)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := liveSet([]string{"Library"}, managed); err == nil {
		t.Fatal("unmanaged thermostat accepted")
	}
	if got, _ := liveSet(nil, managed); len(got) != 0 {
		t.Fatalf("default should be dry: %v", got)
	}
}

func TestListFlagSplitsCommas(t *testing.T) {
	var l listFlag
	l.Set("Gym, Sanctuary Front North")
	l.Set("Library")
	if fmt.Sprint(l) != "[Gym Sanctuary Front North Library]" {
		t.Fatalf("got %q", l)
	}
}
