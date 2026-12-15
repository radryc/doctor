package query

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/cost"
)

// CostStore is the persistent cost surface used by /v1/cost handlers.
type CostStore interface {
	Rows(ctx context.Context, tenant string, from, to time.Time) ([]cost.Row, []string, error)
	Rules(ctx context.Context, tenant string) ([]cost.AllocationRule, error)
	PutRows(ctx context.Context, batch cost.Batch) error
}

// SetCostStore wires the cost store.
func (s *Service) SetCostStore(store CostStore) { s.costStore = store }

func (s *Service) handleCostRouter(w http.ResponseWriter, r *http.Request) {
	if s.costStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "cost store is not configured"})
		return
	}
	if r.Method == http.MethodPost && strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/ingest") {
		s.handleCostIngest(w, r)
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	tenant := s.tenantFromRequest(r)
	from, to := costRange(r)
	rows, days, err := s.costStore.Rows(r.Context(), tenant, from, to)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	rules, err := s.costStore.Rules(r.Context(), tenant)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	allocated, coverage := cost.AllocateRows(rows, rules)
	allocated = s.filterCostPartitions(r, allocated)

	action := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/cost/"), "/")
	switch action {
	case "summary":
		totals := map[string]float64{}
		currencies := map[string]string{}
		for _, item := range allocated {
			totals[item.Partition] += item.Amount
			currencies[item.Partition] = firstNonEmptyString(item.Row.Currency, currencies[item.Partition], "USD")
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant": tenant, "from": from, "to": to, "days": days,
			"total": coverage.Total, "allocated": coverage.Allocated,
			"untagged": coverage.Untagged, "coverage": coverage.Ratio,
			"partitions": totals, "currency": currencies,
		})
	case "breakdown":
		groupBy := strings.TrimSpace(requestParam(r, "groupBy"))
		if groupBy == "" {
			groupBy = "service"
		}
		breakdown := map[string]float64{}
		for _, item := range allocated {
			key := item.Partition
			switch groupBy {
			case "service":
				key = firstNonEmptyString(item.Row.Service, "unknown")
			case "resource":
				key = firstNonEmptyString(item.Row.ResourceID, "unknown")
			case "region":
				key = firstNonEmptyString(item.Row.Region, "unknown")
			}
			breakdown[key] += item.Amount
		}
		writeJSON(w, http.StatusOK, map[string]any{"groupBy": groupBy, "breakdown": breakdown})
	case "trend":
		daily := map[string]float64{}
		for _, item := range allocated {
			if item.Row.UsageStart.IsZero() {
				continue
			}
			daily[item.Row.UsageStart.Format("2006-01-02")] += item.Amount
		}
		keys := make([]string, 0, len(daily))
		for key := range daily {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		points := make([]map[string]any, 0, len(keys))
		for _, key := range keys {
			points = append(points, map[string]any{"date": key, "amount": daily[key]})
		}
		writeJSON(w, http.StatusOK, map[string]any{"trend": points})
	case "forecast":
		if len(rows) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"forecast": nil})
			return
		}
		forecast, err := cost.ForecastDaily(rows, time.Now().UTC(), 0.4)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"forecast": forecast})
	case "coverage":
		writeJSON(w, http.StatusOK, map[string]any{
			"total": coverage.Total, "allocated": coverage.Allocated,
			"untagged": coverage.Untagged, "ratio": coverage.Ratio,
		})
	case "rates":
		now := time.Now().UTC()
		rates := cost.EffectiveRates(rows, rules, now)
		type rateView struct {
			cost.EffectiveRate
			Fresh bool `json:"fresh"`
			Stale bool `json:"stale"`
		}
		views := make(map[string]rateView, len(rates))
		for pool, rate := range rates {
			fresh := rate.Fresh(now, cost.DoctorRateMaxAge)
			views[pool] = rateView{EffectiveRate: rate, Fresh: fresh, Stale: !fresh}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant": tenant, "generatedAt": now, "maxAgeSeconds": int(cost.DoctorRateMaxAge.Seconds()),
			"rates": views,
		})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown cost endpoint"})
	}
}

func (s *Service) handleCostIngest(w http.ResponseWriter, r *http.Request) {
	var batch cost.Batch
	if err := decodeJSONBody(r, &batch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if strings.TrimSpace(batch.Tenant) == "" {
		batch.Tenant = s.tenantFromRequest(r)
	}
	if _, err := time.Parse("2006-01-02", strings.TrimSpace(batch.Period)); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period must be YYYY-MM-DD"})
		return
	}
	if err := s.costStore.PutRows(r.Context(), batch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"tenant": batch.Tenant, "period": batch.Period, "rows": len(batch.Rows)})
}

func decodeJSONBody(r *http.Request, target any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 16<<20)).Decode(target)
}

func costRange(r *http.Request) (time.Time, time.Time) {
	now := time.Now().UTC()
	to := parseCostTime(requestParam(r, "to"))
	if to.IsZero() {
		to = now
	}
	from := parseCostTime(requestParam(r, "from"))
	if from.IsZero() {
		from = to.AddDate(0, 0, -30)
	}
	return from, to
}

func parseCostTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

func (s *Service) filterCostPartitions(r *http.Request, items []cost.Allocated) []cost.Allocated {
	requested := strings.TrimSpace(requestParam(r, "partition"))
	if s.policyGate == nil || !s.policyGate.Enforced() {
		if requested == "" {
			return items
		}
		out := make([]cost.Allocated, 0, len(items))
		for _, item := range items {
			if item.Partition == requested {
				out = append(out, item)
			}
		}
		return out
	}
	identity := identityFromContext(r.Context())
	out := make([]cost.Allocated, 0, len(items))
	for _, item := range items {
		if requested != "" && item.Partition != requested {
			continue
		}
		if s.policyGate.CanSeePartition(identity, item.Partition) {
			out = append(out, item)
		}
	}
	return out
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
