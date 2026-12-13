package appobs

import (
	"bytes"
	"testing"

	"github.com/google/pprof/profile"
)

func buildProfile(t *testing.T, stacks map[string]int64) []byte {
	t.Helper()
	prof := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "samples", Unit: "count"}},
		PeriodType: &profile.ValueType{Type: "cpu", Unit: "nanoseconds"},
	}
	nextID := uint64(1)
	funcs := map[string]*profile.Function{}
	locFor := func(name string) *profile.Location {
		fn, ok := funcs[name]
		if !ok {
			fn = &profile.Function{ID: nextID, Name: name, SystemName: name}
			nextID++
			funcs[name] = fn
			prof.Function = append(prof.Function, fn)
		}
		loc := &profile.Location{ID: nextID, Line: []profile.Line{{Function: fn}}}
		nextID++
		prof.Location = append(prof.Location, loc)
		return loc
	}
	for stack, value := range stacks {
		var names []string
		start := 0
		for i := 0; i <= len(stack); i++ {
			if i == len(stack) || stack[i] == ';' {
				if i > start {
					names = append(names, stack[start:i])
				}
				start = i + 1
			}
		}
		// pprof stores locations leaf-first.
		locs := make([]*profile.Location, 0, len(names))
		for i := len(names) - 1; i >= 0; i-- {
			locs = append(locs, locFor(names[i]))
		}
		prof.Sample = append(prof.Sample, &profile.Sample{
			Location: locs, Value: []int64{value},
		})
	}
	var buf bytes.Buffer
	if err := prof.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseFlamegraph(t *testing.T) {
	chunk := buildProfile(t, map[string]int64{
		"main;api;handler": 30,
		"main;api;db":      10,
	})
	stacks, total, err := ParseFlamegraph(chunk, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 40 {
		t.Fatalf("total=%d", total)
	}
	if len(stacks) != 2 || stacks[0].Stack != "main;api;handler" || stacks[0].Value != 30 {
		t.Fatalf("stacks=%+v", stacks)
	}
}

func TestDiffFlamegraphs(t *testing.T) {
	current := buildProfile(t, map[string]int64{"main;api;handler": 40, "main;api;new": 5})
	baseline := buildProfile(t, map[string]int64{"main;api;handler": 10})
	diff, err := DiffFlamegraphs(current, baseline, 0)
	if err != nil {
		t.Fatal(err)
	}
	if diff.CurrentTotal != 45 || diff.BaselineTotal != 10 {
		t.Fatalf("totals=%+v", diff)
	}
	if len(diff.Stacks) != 2 {
		t.Fatalf("stacks=%+v", diff.Stacks)
	}
	if diff.Stacks[0].Delta != 30 {
		t.Fatalf("largest delta=%+v", diff.Stacks[0])
	}
}
