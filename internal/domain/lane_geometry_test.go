package domain

import (
	"encoding/json"
	"testing"
)

func TestNormPointsJSONIsPairs(t *testing.T) {
	ps := NormPoints{{X: 0.25, Y: 1}, {X: 0, Y: 0.5}}
	b, _ := json.Marshal(ps)
	if string(b) != `[[0.25,1],[0,0.5]]` {
		t.Fatalf("json: %s", b)
	}
	var back NormPoints
	if err := json.Unmarshal(b, &back); err != nil || len(back) != 2 || back[0] != ps[0] {
		t.Fatalf("back: %v %v", back, err)
	}
	if v, _ := (NormPoints{}).Value(); v != nil {
		t.Fatalf("empty stored as %v, want NULL", v)
	}
}

func TestValidateLaneGeometry(t *testing.T) {
	sq := NormPoints{{X: 0, Y: 0.5}, {X: 1, Y: 0.5}, {X: 1, Y: 1}}
	line := NormPoints{{X: 0, Y: 0.9}, {X: 1, Y: 0.9}}
	ok := []struct {
		dir        DirectionType
		zone, line NormPoints
	}{
		{DirectionEntry, nil, nil},
		{DirectionEntry, sq, line},
		{DirectionExit, sq, nil},
	}
	for _, c := range ok {
		if err := ValidateLaneGeometry(c.dir, c.zone, c.line); err != nil {
			t.Fatalf("%v %v %v: %v", c.dir, c.zone, c.line, err)
		}
	}
	bad := []struct {
		dir        DirectionType
		zone, line NormPoints
	}{
		{DirectionEntry, sq[:2], nil},
		{DirectionEntry, NormPoints{{X: 1.2, Y: 0}, {X: 0, Y: 0}, {X: 0, Y: 1}}, nil},
		{DirectionExit, sq, line},
		{DirectionEntry, nil, line[:1]},
		{DirectionEntry, nil, NormPoints{line[0], line[0]}},
	}
	for _, c := range bad {
		if err := ValidateLaneGeometry(c.dir, c.zone, c.line); err == nil {
			t.Fatalf("%v %v %v: want error", c.dir, c.zone, c.line)
		}
	}
}
