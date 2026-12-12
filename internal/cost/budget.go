package cost

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// Budget is a monthly (or custom period) spend ceiling for one scope.
type Budget struct {
	ID        string  `json:"id" yaml:"id"`
	Tenant    string  `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	Partition string  `json:"partition,omitempty" yaml:"partition,omitempty"`
	Service   string  `json:"service,omitempty" yaml:"service,omitempty"`
	Amount    float64 `json:"amount" yaml:"amount"`
	Currency  string  `json:"currency,omitempty" yaml:"currency,omitempty"`
	Period    string  `json:"period,omitempty" yaml:"period,omitempty"`   // monthly (default)
	AlertAt   []int   `json:"alertAt,omitempty" yaml:"alertAt,omitempty"` // defaults 50/80/100
	Owner     string  `json:"owner,omitempty" yaml:"owner,omitempty"`
}

// Normalize applies defaults.
func (b *Budget) Normalize() {
	if b.Period == "" {
		b.Period = "monthly"
	}
	if b.Currency == "" {
		b.Currency = "USD"
	}
	if len(b.AlertAt) == 0 {
		b.AlertAt = []int{50, 80, 100}
	}
}

// Validate checks a budget definition.
func (b *Budget) Validate() error {
	b.Normalize()
	if b.ID == "" {
		return fmt.Errorf("cost: budget id is required")
	}
	if b.Amount <= 0 {
		return fmt.Errorf("cost: budget %q amount must be positive", b.ID)
	}
	if b.Period != "monthly" && b.Period != "daily" {
		return fmt.Errorf("cost: budget %q period must be daily or monthly", b.ID)
	}
	for _, threshold := range b.AlertAt {
		if threshold <= 0 || threshold > 1000 {
			return fmt.Errorf("cost: budget %q threshold %d must be 1-1000", b.ID, threshold)
		}
	}
	return nil
}

// Matches reports whether an allocation belongs to the budget scope.
func (b Budget) Matches(tenant, partition, service string) bool {
	if b.Tenant != "" && b.Tenant != tenant {
		return false
	}
	if b.Partition != "" && b.Partition != partition {
		return false
	}
	if b.Service != "" && b.Service != service {
		return false
	}
	return true
}

// BudgetStatus is the evaluated state of a budget.
type BudgetStatus struct {
	Budget     Budget  `json:"budget"`
	Spend      float64 `json:"spend"`
	Percent    float64 `json:"percent"`
	Fired      []int   `json:"fired,omitempty"`
	Next       int     `json:"next,omitempty"`
	OverBudget bool    `json:"overBudget"`
}

// EvaluateBudget compares spend against the budget thresholds. Thresholds are
// reported in ascending order and only the highest crossed threshold is new;
// callers dedupe alerts by budget id + threshold.
func EvaluateBudget(budget Budget, spend float64) BudgetStatus {
	if err := budget.Validate(); err != nil {
		return BudgetStatus{Budget: budget}
	}
	thresholds := append([]int(nil), budget.AlertAt...)
	sort.Ints(thresholds)
	status := BudgetStatus{Budget: budget, Spend: spend}
	if budget.Amount > 0 {
		status.Percent = spend / budget.Amount * 100
	}
	for _, threshold := range thresholds {
		if status.Percent >= float64(threshold) {
			status.Fired = append(status.Fired, threshold)
		} else if status.Next == 0 {
			status.Next = threshold
		}
	}
	status.OverBudget = status.Percent >= 100
	return status
}

// BudgetInput is one allocation row used to compute spend.
type BudgetInput struct {
	Tenant    string
	Partition string
	Service   string
	Amount    float64
}

// EvaluateBudgets sums matching allocations per budget.
func EvaluateBudgets(budgets []Budget, inputs []BudgetInput) []BudgetStatus {
	out := make([]BudgetStatus, 0, len(budgets))
	for _, budget := range budgets {
		var spend float64
		for _, input := range inputs {
			if budget.Matches(input.Tenant, input.Partition, input.Service) {
				spend += input.Amount
			}
		}
		out = append(out, EvaluateBudget(budget, spend))
	}
	return out
}

// Forecast projects daily spend with an EWMA level and weekday factors.
type Forecast struct {
	Method string  `json:"method"`
	Next30 float64 `json:"next30"`
	Next90 float64 `json:"next90"`
	Lower  float64 `json:"lower"`
	Upper  float64 `json:"upper"`
	Days   int     `json:"days"`
	Mean   float64 `json:"mean"`
	StdDev float64 `json:"stdDev"`
}

// ForecastDaily builds a 30/90 day forecast from normalized rows. The point
// estimate is EWMA(alpha=0.4) × weekday factor; the band is ±1.96σ of the
// residuals, clamped at zero.
func ForecastDaily(rows []Row, now time.Time, alpha float64) (Forecast, error) {
	if alpha <= 0 || alpha > 1 {
		alpha = 0.4
	}
	daily := map[time.Time]float64{}
	for _, row := range rows {
		if row.UsageStart.IsZero() {
			continue
		}
		day := time.Date(row.UsageStart.Year(), row.UsageStart.Month(), row.UsageStart.Day(), 0, 0, 0, 0, time.UTC)
		if day.After(now) {
			continue
		}
		daily[day] += row.Amount()
	}
	if len(daily) == 0 {
		return Forecast{}, fmt.Errorf("cost: forecast needs at least one day of rows")
	}
	days := make([]time.Time, 0, len(daily))
	for day := range daily {
		days = append(days, day)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })

	// Weekday factors: mean of each weekday over the overall mean.
	var total float64
	weekdaySum := map[time.Weekday]float64{}
	weekdayCount := map[time.Weekday]int{}
	for _, day := range days {
		value := daily[day]
		total += value
		weekdaySum[day.Weekday()] += value
		weekdayCount[day.Weekday()]++
	}
	overall := total / float64(len(days))
	factors := map[time.Weekday]float64{}
	for weekday := time.Sunday; weekday <= time.Saturday; weekday++ {
		if weekdayCount[weekday] == 0 || overall == 0 {
			factors[weekday] = 1
			continue
		}
		factors[weekday] = (weekdaySum[weekday] / float64(weekdayCount[weekday])) / overall
	}

	var level float64
	residuals := make([]float64, 0, len(days))
	first := true
	for _, day := range days {
		value := daily[day]
		if first {
			level = value
			first = false
			continue
		}
		residuals = append(residuals, value-level*factors[day.Weekday()])
		level = alpha*value + (1-alpha)*level
	}
	mean, stddev := stats(residuals)
	last := days[len(days)-1]
	var next30, next90 float64
	for i := 1; i <= 90; i++ {
		day := last.AddDate(0, 0, i)
		value := math.Max(0, level*factors[day.Weekday()])
		if i <= 30 {
			next30 += value
		}
		next90 += value
	}
	return Forecast{
		Method: "ewma-weekday", Next30: next30, Next90: next90,
		Lower: math.Max(0, next30-1.96*stddev), Upper: next30 + 1.96*stddev,
		Days: len(days), Mean: mean, StdDev: stddev,
	}, nil
}

func stats(values []float64) (mean, stddev float64) {
	if len(values) == 0 {
		return 0, 0
	}
	var sum float64
	for _, value := range values {
		sum += value
	}
	mean = sum / float64(len(values))
	var variance float64
	for _, value := range values {
		variance += (value - mean) * (value - mean)
	}
	return mean, math.Sqrt(variance / float64(len(values)))
}
