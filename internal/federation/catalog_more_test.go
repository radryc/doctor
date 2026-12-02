package federation

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseSnapshotVariants(t *testing.T) {
	t.Parallel()

	snapshot, err := ParseSnapshot([]byte(`
version: v1
targets:
  - id: a
    account: "1"
    region: us-east-1
    endpoint: http://a
    token_ref: ref-a
`))
	if err != nil || snapshot.Version != "v1" || len(snapshot.Targets) != 1 {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}

	bare, err := ParseSnapshot([]byte(`
- id: a
  account: "1"
  region: us-east-1
  endpoint: http://a
  token_ref: ref-a
`))
	if err != nil || len(bare.Targets) != 1 {
		t.Fatalf("bare list = %+v, %v", bare, err)
	}

	if _, err := ParseSnapshot([]byte(`targets: []`)); err == nil {
		t.Fatal("empty snapshot was accepted")
	}
	if _, err := ParseSnapshot([]byte(`not: [valid`)); err == nil {
		t.Fatal("invalid YAML was accepted")
	}
}

func TestLoadCatalogFile(t *testing.T) {
	t.Parallel()

	if _, err := LoadCatalogFile(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("missing file was accepted")
	}
	path := filepath.Join(t.TempDir(), "catalog.yaml")
	body := `targets:
  - id: a
    account: "1"
    region: us-east-1
    endpoint: http://a
    token_ref: ref-a
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, err := LoadCatalogFile(path)
	if err != nil {
		t.Fatalf("LoadCatalogFile: %v", err)
	}
	if catalog.Len() != 1 {
		t.Fatalf("len = %d", catalog.Len())
	}
	snapshot, err := LoadSnapshotFile(path)
	if err != nil || len(snapshot.Targets) != 1 {
		t.Fatalf("LoadSnapshotFile = %+v, %v", snapshot, err)
	}
}

func TestCatalogStatsAndLogGroups(t *testing.T) {
	t.Parallel()

	catalog, err := LoadCatalog([]byte(`
targets:
  - id: b
    account: "2"
    region: eu-west-1
    partitions: [p2]
    endpoint: http://b
    token_ref: ref-b
    log_groups: [guardian/2/eu-west-1/p2/api, other-group]
  - id: a
    account: "1"
    region: us-east-1
    partitions: [p1]
    endpoint: http://a
    token_ref: ref-a
    log_groups: [guardian/1/us-east-1/p1/api]
`))
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	if catalog.Len() != 2 {
		t.Fatalf("len = %d", catalog.Len())
	}
	stats := catalog.Stats()
	if stats.Targets != 2 || stats.Partitions != 2 || stats.Regions["us-east-1"] != 1 || stats.Regions["eu-west-1"] != 1 {
		t.Fatalf("stats = %+v", stats)
	}

	groups := catalog.LogGroupsMatching(`guardian/.*/api`)
	if len(groups) != 2 || groups[0] != "guardian/1/us-east-1/p1/api" {
		t.Fatalf("log groups = %v", groups)
	}
	if got := catalog.LogGroupsMatching("["); got != nil {
		t.Fatalf("invalid regex = %v", got)
	}
	if got := catalog.LogGroupsMatching(""); got != nil {
		t.Fatalf("empty regex = %v", got)
	}

	if target, ok := catalog.ByID(" a "); !ok || target.ID != "a" {
		t.Fatalf("ByID = %+v, %v", target, ok)
	}
	if _, ok := catalog.ByID("missing"); ok {
		t.Fatal("ByID found a missing target")
	}
}

func TestNilCatalogSafety(t *testing.T) {
	t.Parallel()

	var catalog *Catalog
	if catalog.Len() != 0 {
		t.Fatal("nil Len")
	}
	if catalog.Stats().Targets != 0 {
		t.Fatal("nil Stats")
	}
	if _, ok := catalog.ByID("a"); ok {
		t.Fatal("nil ByID")
	}
	if catalog.Targets() != nil || catalog.LogGroupsMatching(".") != nil {
		t.Fatal("nil accessors")
	}
	if catalog.ByMetric("") != nil {
		t.Fatal("nil ByMetric")
	}
}
