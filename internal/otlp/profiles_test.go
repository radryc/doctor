package otlp

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/pprof/profile"
	v1 "github.com/radryc/doctor/internal/otlp/profilesv1"
	commonv1 "github.com/radryc/doctor/internal/otlp/profilesv1/commonv1"
	resourcev1 "github.com/radryc/doctor/internal/otlp/profilesv1/resourcev1"
)

func TestConvertProfiles(t *testing.T) {
	data := &v1.ProfilesData{
		Dictionary: &v1.ProfilesDictionary{
			StringTable: []string{"", "cpu", "nanoseconds", "main", "api", "handler"},
			FunctionTable: []*v1.Function{
				{},
				{NameStrindex: 3}, {NameStrindex: 4}, {NameStrindex: 5},
			},
			LocationTable: []*v1.Location{
				{},
				{Lines: []*v1.Line{{FunctionIndex: 1}}},
				{Lines: []*v1.Line{{FunctionIndex: 2}}},
				{Lines: []*v1.Line{{FunctionIndex: 3}}},
			},
			StackTable: []*v1.Stack{
				{},
				{LocationIndices: []int32{3, 2, 1}},
			},
			MappingTable: []*v1.Mapping{{}},
		},
		ResourceProfiles: []*v1.ResourceProfiles{{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{
				{Key: "service.name", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: "api"}}},
				{Key: "guardian.partition", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: "payments"}}},
			}},
			ScopeProfiles: []*v1.ScopeProfiles{{
				Profiles: []*v1.Profile{{
					SampleType:   &v1.ValueType{TypeStrindex: 1, UnitStrindex: 2},
					PeriodType:   &v1.ValueType{TypeStrindex: 1, UnitStrindex: 2},
					Period:       10000000,
					TimeUnixNano: uint64(time.Now().UnixNano()),
					Samples:      []*v1.Sample{{StackIndex: 1, Values: []int64{10}}},
				}},
			}},
		}},
	}
	chunks, err := ConvertProfiles(data, "default", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 {
		t.Fatalf("chunks=%d", len(chunks))
	}
	chunk := chunks[0]
	if chunk.Service != "api" || chunk.Partition != "payments" || chunk.Type != "cpu" {
		t.Fatalf("chunk=%+v", chunk)
	}
	prof, err := profile.Parse(bytes.NewReader(chunk.Pprof))
	if err != nil {
		t.Fatal(err)
	}
	if len(prof.Sample) != 1 || len(prof.Sample[0].Location) != 3 {
		t.Fatalf("samples=%+v", prof.Sample)
	}
}

func TestConvertProfilesRejectsMissingDictionary(t *testing.T) {
	if _, err := ConvertProfiles(&v1.ProfilesData{}, "default", time.Now()); err == nil {
		t.Fatal("missing dictionary accepted")
	}
}
