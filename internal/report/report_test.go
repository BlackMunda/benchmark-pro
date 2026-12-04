package report

import "testing"

func TestLoadRoundTrip(t *testing.T) {
	path := t.TempDir() + "/r.json"
	in := Report{SchemaVersion: SchemaVersion, Engine: "sqlite", Benchmarks: []BenchmarkJSON{{Name: "q", Runs: 1, AvgUS: 5, SamplesUS: []float64{5}}}}
	if err := Write(in, path); err != nil {
		t.Fatal(err)
	}
	out, err := Load(path)
	if err != nil || out.Benchmarks[0].Name != "q" || out.Engine != "sqlite" {
		t.Fatalf("round trip failed: %+v, %v", out, err)
	}
}

func TestLoadRejectsWrongSchemaVersion(t *testing.T) {
	path := t.TempDir() + "/r.json"
	if err := Write(Report{SchemaVersion: 99}, path); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("a report from a different schema version must be refused, not mis-compared")
	}
}
