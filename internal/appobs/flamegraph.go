package appobs

import (
	"bytes"
	"fmt"
	"sort"

	"github.com/google/pprof/profile"
)

// StackSample is one collapsed flame-graph stack.
type StackSample struct {
	Stack string `json:"stack"`
	Value int64  `json:"value"`
}

// StackDiff is one stack in a flame-graph diff.
type StackDiff struct {
	Stack    string `json:"stack"`
	Current  int64  `json:"current"`
	Baseline int64  `json:"baseline"`
	Delta    int64  `json:"delta"`
}

// FlamegraphDiff is a current-vs-baseline profile comparison.
type FlamegraphDiff struct {
	CurrentID     string      `json:"currentId"`
	BaselineID    string      `json:"baselineId"`
	CurrentTotal  int64       `json:"currentTotal"`
	BaselineTotal int64       `json:"baselineTotal"`
	Stacks        []StackDiff `json:"stacks"`
}

// ParseFlamegraph turns a pprof chunk into collapsed stacks (root;...;leaf),
// sorted by value. top <= 0 keeps every stack.
func ParseFlamegraph(chunk []byte, top int) ([]StackSample, int64, error) {
	stacks, total, err := collapsedStacks(chunk)
	if err != nil {
		return nil, 0, err
	}
	out := make([]StackSample, 0, len(stacks))
	for stack, value := range stacks {
		out = append(out, StackSample{Stack: stack, Value: value})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Value != out[j].Value {
			return out[i].Value > out[j].Value
		}
		return out[i].Stack < out[j].Stack
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return out, total, nil
}

// DiffFlamegraphs compares two pprof chunks by stack.
func DiffFlamegraphs(current, baseline []byte, top int) (FlamegraphDiff, error) {
	currentStacks, currentTotal, err := collapsedStacks(current)
	if err != nil {
		return FlamegraphDiff{}, err
	}
	baselineStacks, baselineTotal, err := collapsedStacks(baseline)
	if err != nil {
		return FlamegraphDiff{}, err
	}
	seen := map[string]struct{}{}
	for stack := range currentStacks {
		seen[stack] = struct{}{}
	}
	for stack := range baselineStacks {
		seen[stack] = struct{}{}
	}
	out := make([]StackDiff, 0, len(seen))
	for stack := range seen {
		cur := currentStacks[stack]
		base := baselineStacks[stack]
		out = append(out, StackDiff{Stack: stack, Current: cur, Baseline: base, Delta: cur - base})
	}
	sort.Slice(out, func(i, j int) bool {
		absI, absJ := abs64(out[i].Delta), abs64(out[j].Delta)
		if absI != absJ {
			return absI > absJ
		}
		return out[i].Stack < out[j].Stack
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return FlamegraphDiff{CurrentTotal: currentTotal, BaselineTotal: baselineTotal, Stacks: out}, nil
}

func collapsedStacks(chunk []byte) (map[string]int64, int64, error) {
	if len(chunk) == 0 {
		return nil, 0, fmt.Errorf("profiles: empty profile chunk")
	}
	prof, err := profile.Parse(bytes.NewReader(chunk))
	if err != nil {
		return nil, 0, fmt.Errorf("profiles: parse pprof: %w", err)
	}
	stacks := map[string]int64{}
	var total int64
	for _, sample := range prof.Sample {
		var value int64
		for _, v := range sample.Value {
			value += v
		}
		if value == 0 && sample.Value != nil {
			value = sample.Value[0]
		}
		var names []string
		for i := len(sample.Location) - 1; i >= 0; i-- {
			name := "[unknown]"
			if loc := sample.Location[i]; loc != nil && len(loc.Line) > 0 && loc.Line[0].Function != nil {
				name = loc.Line[0].Function.Name
			}
			names = append(names, name)
		}
		stack := ""
		for i, name := range names {
			if i > 0 {
				stack += ";"
			}
			stack += name
		}
		if stack == "" {
			stack = "[unknown]"
		}
		stacks[stack] += value
		total += value
	}
	return stacks, total, nil
}

func abs64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}
