package query

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/radryc/doctor/internal/otlp/profilesv1"
	commonv1 "github.com/radryc/doctor/internal/otlp/profilesv1/commonv1"
	resourcev1 "github.com/radryc/doctor/internal/otlp/profilesv1/resourcev1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestHandleProfileOTLP(t *testing.T) {
	store := &fakeProfileStore{}
	svc := &Service{defaultTenant: "default", profileStore: store}
	export := &v1.ProfilesData{
		Dictionary: &v1.ProfilesDictionary{
			StringTable: []string{"", "cpu", "nanoseconds", "main"},
			FunctionTable: []*v1.Function{
				{}, {NameStrindex: 3},
			},
			LocationTable: []*v1.Location{
				{}, {Lines: []*v1.Line{{FunctionIndex: 1}}},
			},
			StackTable:   []*v1.Stack{{}, {LocationIndices: []int32{1}}},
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
					TimeUnixNano: uint64(time.Now().UnixNano()),
					Samples:      []*v1.Sample{{StackIndex: 1, Values: []int64{5}}},
				}},
			}},
		}},
	}
	body, err := protojson.Marshal(export)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/profiles/otlp", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.handleProfilesRouter(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(store.records) != 1 || store.records[0].Meta.Service != "api" || store.records[0].Partition != "payments" {
		t.Fatalf("records=%+v", store.records)
	}
}
