package otlp

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/google/pprof/profile"
	v1 "github.com/radryc/doctor/internal/otlp/profilesv1"
	resourcev1 "github.com/radryc/doctor/internal/otlp/profilesv1/resourcev1"
)

// ProfileChunk is one pprof blob derived from an OTLP profile.
type ProfileChunk struct {
	Tenant    string
	Partition string
	Service   string
	Version   string
	Pod       string
	Type      string
	At        time.Time
	Pprof     []byte
}

// ConvertProfiles turns an OTLP profiles export into pprof chunks. OTLP
// profiles are dictionary-encoded; this expands the dictionary into the
// standard pprof location/function/sample tables so the rest of Doctor (and
// Grafana's pprof tooling) can consume the chunk unchanged.
func ConvertProfiles(data *v1.ProfilesData, tenant string, now time.Time) ([]ProfileChunk, error) {
	if data == nil {
		return nil, fmt.Errorf("otlp: profiles data is nil")
	}
	dict := data.GetDictionary()
	if dict == nil {
		return nil, fmt.Errorf("otlp: profiles dictionary is missing")
	}
	str := func(index int32) string {
		table := dict.GetStringTable()
		if index < 0 || int(index) >= len(table) {
			return ""
		}
		return table[index]
	}
	var out []ProfileChunk
	for _, resourceProfiles := range data.GetResourceProfiles() {
		service, version, pod, partition := resourceIdentity(resourceProfiles.GetResource())
		for _, scopeProfiles := range resourceProfiles.GetScopeProfiles() {
			for _, otlpProfile := range scopeProfiles.GetProfiles() {
				chunk, err := convertProfile(dict, otlpProfile, str)
				if err != nil {
					return nil, err
				}
				at := now
				if otlpProfile.GetTimeUnixNano() > 0 {
					at = time.Unix(0, int64(otlpProfile.GetTimeUnixNano())).UTC()
				}
				out = append(out, ProfileChunk{
					Tenant: tenant, Partition: partition, Service: service,
					Version: version, Pod: pod, Type: profileType(otlpProfile, str),
					At: at, Pprof: chunk,
				})
			}
		}
	}
	return out, nil
}

func resourceIdentity(res *resourcev1.Resource) (service, version, pod, partition string) {
	if res == nil {
		return "", "", "", ""
	}
	for _, attr := range res.GetAttributes() {
		if attr == nil || attr.GetValue() == nil {
			continue
		}
		switch attr.GetKey() {
		case "service.name":
			service = strings.TrimSpace(attr.GetValue().GetStringValue())
		case "service.version":
			version = strings.TrimSpace(attr.GetValue().GetStringValue())
		case "k8s.pod.name":
			pod = strings.TrimSpace(attr.GetValue().GetStringValue())
		case "guardian.partition", "guardian_partition":
			partition = strings.TrimSpace(attr.GetValue().GetStringValue())
		}
	}
	if service == "" {
		service = "unknown"
	}
	return service, version, pod, partition
}

func profileType(p *v1.Profile, str func(int32) string) string {
	if vt := p.GetSampleType(); vt != nil {
		name := strings.TrimSpace(str(vt.GetTypeStrindex()))
		if name != "" {
			return strings.ToLower(strings.ReplaceAll(name, " ", "_"))
		}
	}
	return "cpu"
}

func convertProfile(dict *v1.ProfilesDictionary, otlpProfile *v1.Profile, str func(int32) string) ([]byte, error) {
	prof := &profile.Profile{
		TimeNanos:     int64(otlpProfile.GetTimeUnixNano()),
		DurationNanos: int64(otlpProfile.GetDurationNano()),
		Period:        otlpProfile.GetPeriod(),
	}
	if vt := otlpProfile.GetSampleType(); vt != nil {
		prof.SampleType = []*profile.ValueType{{Type: str(vt.GetTypeStrindex()), Unit: str(vt.GetUnitStrindex())}}
	} else {
		prof.SampleType = []*profile.ValueType{{Type: "samples", Unit: "count"}}
	}
	if vt := otlpProfile.GetPeriodType(); vt != nil {
		prof.PeriodType = &profile.ValueType{Type: str(vt.GetTypeStrindex()), Unit: str(vt.GetUnitStrindex())}
	}

	mappings := dict.GetMappingTable()
	locations := dict.GetLocationTable()
	functions := dict.GetFunctionTable()
	stacks := dict.GetStackTable()

	// Proto table index 0 is the zero value and is never referenced. Build
	// dense pprof slices and index maps so pprof never sees a nil entry.
	mappingByIndex := make(map[int32]*profile.Mapping, len(mappings))
	for i := 1; i < len(mappings); i++ {
		mapping := mappings[i]
		if mapping == nil {
			continue
		}
		pm := &profile.Mapping{
			ID:    uint64(len(prof.Mapping) + 1),
			Start: mapping.GetMemoryStart(), Limit: mapping.GetMemoryLimit(),
			Offset: mapping.GetFileOffset(), File: str(mapping.GetFilenameStrindex()),
		}
		prof.Mapping = append(prof.Mapping, pm)
		mappingByIndex[int32(i)] = pm
	}
	functionByIndex := make(map[int32]*profile.Function, len(functions))
	for i := 1; i < len(functions); i++ {
		fn := functions[i]
		if fn == nil {
			continue
		}
		pf := &profile.Function{
			ID: uint64(len(prof.Function) + 1), Name: str(fn.GetNameStrindex()),
			SystemName: str(fn.GetSystemNameStrindex()),
			Filename:   str(fn.GetFilenameStrindex()),
			StartLine:  fn.GetStartLine(),
		}
		prof.Function = append(prof.Function, pf)
		functionByIndex[int32(i)] = pf
	}
	locationByIndex := make(map[int32]*profile.Location, len(locations))
	for i := 1; i < len(locations); i++ {
		loc := locations[i]
		if loc == nil {
			continue
		}
		pl := &profile.Location{ID: uint64(len(prof.Location) + 1), Address: loc.GetAddress()}
		pl.Mapping = mappingByIndex[loc.GetMappingIndex()]
		for _, line := range loc.GetLines() {
			if line == nil {
				continue
			}
			pl.Line = append(pl.Line, profile.Line{
				Function: functionByIndex[line.GetFunctionIndex()],
				Line:     line.GetLine(), Column: line.GetColumn(),
			})
		}
		prof.Location = append(prof.Location, pl)
		locationByIndex[int32(i)] = pl
	}
	for _, sample := range otlpProfile.GetSamples() {
		if sample == nil {
			continue
		}
		var locs []*profile.Location
		stackIdx := sample.GetStackIndex()
		if stackIdx > 0 && int(stackIdx) < len(stacks) && stacks[stackIdx] != nil {
			for _, locIdx := range stacks[stackIdx].GetLocationIndices() {
				if loc := locationByIndex[locIdx]; loc != nil {
					locs = append(locs, loc)
				}
			}
		}
		values := append([]int64(nil), sample.GetValues()...)
		if len(values) == 0 {
			values = []int64{1}
		}
		prof.Sample = append(prof.Sample, &profile.Sample{Location: locs, Value: values})
	}
	if len(prof.Sample) == 0 {
		return nil, fmt.Errorf("otlp: profile has no samples")
	}
	var buf bytes.Buffer
	if err := prof.Write(&buf); err != nil {
		return nil, fmt.Errorf("otlp: encode pprof: %w", err)
	}
	return buf.Bytes(), nil
}
