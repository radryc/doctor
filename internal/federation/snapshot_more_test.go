package federation

import (
	"context"
	"testing"
)

func TestFederationSnapshotHash(t *testing.T) {
	t.Parallel()

	first := Snapshot{Version: "v1", Targets: []Target{{ID: "a", Account: "1"}}}
	second := Snapshot{Version: "v2", Targets: []Target{{ID: "a", Account: "1"}}}
	hash1, err := federationSnapshotHash(first)
	if err != nil {
		t.Fatal(err)
	}
	hash2, err := federationSnapshotHash(second)
	if err != nil {
		t.Fatal(err)
	}
	if hash1 != hash2 {
		t.Fatal("version changed the snapshot hash")
	}
	second.Targets[0].Account = "2"
	hash3, err := federationSnapshotHash(second)
	if err != nil {
		t.Fatal(err)
	}
	if hash3 == hash1 {
		t.Fatal("target change did not change the snapshot hash")
	}
}

func TestExpectedVersionAbsentAndPresent(t *testing.T) {
	t.Parallel()

	controller, _, _ := newControllerForTest(t)
	version, err := controller.expectedVersion(context.Background())
	if err != nil || version != "absent" {
		t.Fatalf("expectedVersion empty = %q, %v", version, err)
	}
	if err := controller.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	version, err = controller.expectedVersion(context.Background())
	if err != nil || version == "" || version == "absent" {
		t.Fatalf("expectedVersion after sync = %q, %v", version, err)
	}
}

func TestCloneStringMap(t *testing.T) {
	t.Parallel()

	if cloneStringMap(nil) != nil {
		t.Fatal("nil map")
	}
	in := map[string]string{"a": "b"}
	out := cloneStringMap(in)
	out["a"] = "c"
	if in["a"] != "b" {
		t.Fatal("clone aliased the source map")
	}
}
