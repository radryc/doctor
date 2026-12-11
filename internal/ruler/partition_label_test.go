package ruler

import "testing"

func TestValidatePartitionPreservation(t *testing.T) {
	exprRef := &File{Groups: []Group{{Name: "g", Rules: []Rule{
		{Record: "r", Expr: `sum by (guardian_partition) (up)`},
	}}}}
	if err := exprRef.ValidatePartitionPreservation(); err != nil {
		t.Fatalf("expression reference should pass: %v", err)
	}

	labelSet := &File{Groups: []Group{{Name: "g", Rules: []Rule{
		{Record: "r", Expr: "up", Labels: map[string]string{"guardian_partition": "payments"}},
	}}}}
	if err := labelSet.ValidatePartitionPreservation(); err != nil {
		t.Fatalf("static label should pass: %v", err)
	}

	drops := &File{Groups: []Group{{Name: "g", Rules: []Rule{
		{Record: "r", Expr: "sum(up)"},
	}}}}
	if err := drops.ValidatePartitionPreservation(); err == nil {
		t.Fatal("expected rejection of a rule that drops guardian_partition")
	}
}
