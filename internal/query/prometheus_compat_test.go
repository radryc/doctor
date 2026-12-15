package query

import (
	"fmt"
	"testing"
)

func TestCapLabelValues(t *testing.T) {
	values := make([]string, maxLabelValues+10)
	for i := range values {
		values[i] = fmt.Sprintf("v-%04d", i)
	}
	if got := capLabelValues(values); len(got) != maxLabelValues {
		t.Fatalf("len=%d", len(got))
	}
	if got := capLabelValues([]string{"a", "b"}); len(got) != 2 {
		t.Fatalf("small list changed: %v", got)
	}
}
