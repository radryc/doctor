package cost

import (
	"testing"
	"time"
)

func TestEvaluateBudget(t *testing.T) {
	budget := Budget{ID: "platform", Partition: "platform", Amount: 1000}
	status := EvaluateBudget(budget, 820)
	if status.Percent < 81.9 || status.Percent > 82.1 {
		t.Fatalf("percent = %f", status.Percent)
	}
	if len(status.Fired) != 2 || status.Fired[0] != 50 || status.Fired[1] != 80 {
		t.Fatalf("fired = %v", status.Fired)
	}
	if status.Next != 100 || status.OverBudget {
		t.Fatalf("status = %+v", status)
	}
	over := EvaluateBudget(budget, 1200)
	if !over.OverBudget || over.Next != 0 {
		t.Fatalf("over = %+v", over)
	}
	if bad := EvaluateBudget(Budget{ID: "x", Amount: 0}, 10); bad.Percent != 0 {
		t.Fatalf("invalid budget = %+v", bad)
	}
}

func TestEvaluateBudgetsScope(t *testing.T) {
	budgets := []Budget{
		{ID: "all", Amount: 1000},
		{ID: "platform", Partition: "platform", Amount: 500},
		{ID: "svc", Service: "EC2", Amount: 200},
	}
	inputs := []BudgetInput{
		{Tenant: "default", Partition: "platform", Service: "EC2", Amount: 150},
		{Tenant: "default", Partition: "payments", Service: "S3", Amount: 50},
	}
	statuses := EvaluateBudgets(budgets, inputs)
	if len(statuses) != 3 {
		t.Fatalf("statuses = %+v", statuses)
	}
	if statuses[0].Spend != 200 || statuses[1].Spend != 150 || statuses[2].Spend != 150 {
		t.Fatalf("spend = %v %v %v", statuses[0].Spend, statuses[1].Spend, statuses[2].Spend)
	}
}

func TestForecastDaily(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var rows []Row
	for i := 0; i < 28; i++ {
		day := start.AddDate(0, 0, i)
		amount := 100.0
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			amount = 50
		}
		rows = append(rows, Row{UsageStart: day, Cost: amount, Currency: "USD"})
	}
	forecast, err := ForecastDaily(rows, start.AddDate(0, 0, 28), 0.4)
	if err != nil {
		t.Fatal(err)
	}
	if forecast.Days != 28 || forecast.Next30 <= 0 || forecast.Next90 <= forecast.Next30 {
		t.Fatalf("forecast = %+v", forecast)
	}
	if forecast.Lower > forecast.Next30 || forecast.Upper < forecast.Next30 {
		t.Fatalf("band = %+v", forecast)
	}
	if _, err := ForecastDaily(nil, time.Now(), 0); err == nil {
		t.Fatal("empty rows should fail")
	}
	// Future rows are ignored.
	rows = append(rows, Row{UsageStart: start.AddDate(0, 0, 100), Cost: 999999})
	again, err := ForecastDaily(rows, start.AddDate(0, 0, 28), 0.4)
	if err != nil || again.Next30 > 10000 {
		t.Fatalf("future rows leaked: forecast=%+v err=%v", again, err)
	}
}
