package ruler

import (
	"container/heap"
	"context"
	"hash/fnv"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/radryc/monofs/pkg/authz/policy"
	"golang.org/x/time/rate"
)

// GroupEvaluator evaluates one group and returns per-rule results.
type GroupEvaluator interface {
	EvaluateGroup(ctx context.Context, group Group) []EvalResult
}

// RuleCostLimits exposes the partition rule evaluation budget.
type RuleCostLimits interface {
	RulesQuota(partition string) policy.RulesQuota
}

// Scheduler reloads rule groups and evaluates them on their intervals using a
// bounded worker pool.
type Scheduler struct {
	Evaluator    GroupEvaluator
	Load         func(ctx context.Context) ([]GroupRef, error)
	Limits       RuleCostLimits
	Workers      int
	PollInterval time.Duration
	Logger       *log.Logger
	Now          func() time.Time
	// CatchUp bounds in-process catch-up after a pause. Zero disables it.
	CatchUp time.Duration
	// MaxCatchUpTicks caps replay work per scheduling cycle. Zero uses 60.
	MaxCatchUpTicks int

	mu       sync.Mutex
	stats    SchedulerStats
	budgetMu sync.Mutex
	budgets  map[string]*ruleBudget
}

type ruleBudget struct {
	limiter *rate.Limiter
	limit   int64
}

// SchedulerStats reports scheduler state for health endpoints.
type SchedulerStats struct {
	Groups    int       `json:"groups"`
	Due       int64     `json:"due"`
	Evaluated int64     `json:"evaluated"`
	CatchUp   int64     `json:"catchUp"`
	Skipped   int64     `json:"skipped"`
	LastLoad  time.Time `json:"lastLoad"`
	LastError string    `json:"lastError,omitempty"`
}

// groupEvaluatorAt is implemented by Evaluator so the scheduler can evaluate
// at the scheduled tick (and replay missed ticks) instead of "now".
type groupEvaluatorAt interface {
	EvaluateGroupAt(ctx context.Context, group Group, at time.Time) []EvalResult
}

func (s *Scheduler) evaluateTick(ctx context.Context, group Group, at time.Time) {
	var results []EvalResult
	if evaluator, ok := s.Evaluator.(groupEvaluatorAt); ok {
		results = evaluator.EvaluateGroupAt(ctx, group, at)
	} else {
		results = s.Evaluator.EvaluateGroup(ctx, group)
	}
	for _, result := range results {
		if result.Error != "" && s.Logger != nil {
			s.Logger.Printf("rules: group=%s rule=%s error=%s", result.Group, result.Rule, result.Error)
		}
	}
}

// Stats returns a snapshot of scheduler counters.
func (s *Scheduler) Stats() SchedulerStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

type scheduledGroup struct {
	ref      GroupRef
	interval time.Duration
	next     time.Time
	index    int
	// running prevents a slow evaluation from overlapping the next tick of the
	// same group. It is accessed from worker goroutines, hence atomic.
	running atomic.Bool
}

type groupHeap []*scheduledGroup

func (h groupHeap) Len() int           { return len(h) }
func (h groupHeap) Less(i, j int) bool { return h[i].next.Before(h[j].next) }
func (h groupHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *groupHeap) Push(x any) {
	item := x.(*scheduledGroup)
	item.index = len(*h)
	*h = append(*h, item)
}
func (h *groupHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	old[n-1] = nil
	item.index = -1
	*h = old[:n-1]
	return item
}

// Run evaluates groups until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	if s.Workers <= 0 {
		s.Workers = 8
	}
	if s.PollInterval <= 0 {
		s.PollInterval = 30 * time.Second
	}
	if s.Now == nil {
		s.Now = func() time.Time { return time.Now().UTC() }
	}

	groups := make(map[string]*scheduledGroup)
	pending := &groupHeap{}
	heap.Init(pending)
	if s.budgets == nil {
		s.budgets = map[string]*ruleBudget{}
	}

	reload := func() {
		refs, err := s.Load(ctx)
		if err != nil {
			s.setLoadError(err)
			return
		}
		seen := make(map[string]struct{}, len(refs))
		now := s.Now()
		for _, ref := range refs {
			key := ref.Partition + "/" + ref.Group
			seen[key] = struct{}{}
			if existing, ok := groups[key]; ok {
				existing.ref = ref
				continue
			}
			interval := groupInterval(ref)
			group := &scheduledGroup{
				ref:      ref,
				interval: interval,
				next:     now.Add(jitter(key, interval)),
			}
			groups[key] = group
			heap.Push(pending, group)
		}
		for key, group := range groups {
			if _, ok := seen[key]; !ok {
				if group.index >= 0 {
					heap.Remove(pending, group.index)
				}
				delete(groups, key)
			}
		}
		s.mu.Lock()
		s.stats.Groups = len(groups)
		s.stats.LastLoad = now
		s.stats.LastError = ""
		s.mu.Unlock()
	}

	reload()
	reloadTicker := time.NewTicker(s.PollInterval)
	defer reloadTicker.Stop()

	sem := make(chan struct{}, s.Workers)
	var wg sync.WaitGroup

	for {
		now := s.Now()
		if pending.Len() == 0 || !(*pending)[0].next.After(now) {
			if pending.Len() == 0 {
				select {
				case <-ctx.Done():
					wg.Wait()
					return
				case <-reloadTicker.C:
					reload()
					continue
				}
			}
			group := heap.Pop(pending).(*scheduledGroup)
			tick := group.next
			// Advance the schedule to the next future boundary. Catch-up (when
			// enabled) replays the gap below in the worker, bounded by
			// CatchUp and MaxCatchUpTicks.
			if !group.next.After(now) {
				group.next = now.Add(group.interval)
			}
			if group.running.Load() {
				// The previous evaluation is still in flight. Reschedule instead
				// of starting an overlapping copy of the same rule group.
				heap.Push(pending, group)
				continue
			}
			if !s.allowBudget(group.ref) {
				s.mu.Lock()
				s.stats.Skipped++
				s.mu.Unlock()
				if s.Logger != nil {
					s.Logger.Printf("rules: partition=%s group=%s skipped: evaluation budget exhausted", group.ref.Partition, group.ref.Group)
				}
				heap.Push(pending, group)
				continue
			}
			group.running.Store(true)
			heap.Push(pending, group)

			s.mu.Lock()
			s.stats.Due++
			s.mu.Unlock()

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				wg.Wait()
				return
			}
			wg.Add(1)
			go func(group *scheduledGroup, ref GroupRef, tick time.Time) {
				defer wg.Done()
				defer func() { <-sem }()
				defer func() {
					group.running.Store(false)
					s.mu.Lock()
					s.stats.Evaluated++
					s.mu.Unlock()
				}()
				s.evaluateTick(ctx, groupForRef(ref), tick)
				if s.CatchUp <= 0 {
					return
				}
				start := tick
				if now.Sub(start) > s.CatchUp {
					start = now.Add(-s.CatchUp)
				}
				limit := s.MaxCatchUpTicks
				if limit <= 0 {
					limit = 60
				}
				replayed := 0
				for next := start.Add(group.interval); !next.After(now) && replayed < limit; next = next.Add(group.interval) {
					s.evaluateTick(ctx, groupForRef(ref), next)
					replayed++
					s.mu.Lock()
					s.stats.CatchUp++
					s.mu.Unlock()
				}
			}(group, group.ref, tick)
			continue
		}

		wait := time.Until((*pending)[0].next)
		if s.Now != nil {
			wait = (*pending)[0].next.Sub(s.Now())
		}
		if wait > time.Second {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			wg.Wait()
			return
		case <-reloadTicker.C:
			timer.Stop()
			reload()
		case <-timer.C:
		}
	}
}

func (s *Scheduler) setLoadError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.LastError = err.Error()
}

func groupInterval(ref GroupRef) time.Duration {
	if ref.File == nil || len(ref.File.Groups) == 0 {
		return time.Minute
	}
	return ref.File.Groups[0].IntervalOrDefault()
}

func (s *Scheduler) allowBudget(ref GroupRef) bool {
	if s == nil || s.Limits == nil {
		return true
	}
	q := s.Limits.RulesQuota(ref.Partition)
	if q.MaxEvaluationCostPerSecond <= 0 {
		return true
	}
	cost := 1
	if ref.File != nil {
		cost = 0
		for _, group := range ref.File.Groups {
			cost += len(group.Rules)
		}
		if cost == 0 {
			cost = 1
		}
	}
	limit := q.MaxEvaluationCostPerSecond
	burst := int(limit)
	if burst < cost {
		burst = cost
	}
	s.budgetMu.Lock()
	budget := s.budgets[ref.Partition]
	if budget == nil {
		budget = &ruleBudget{limiter: rate.NewLimiter(rate.Limit(limit), burst), limit: limit}
		s.budgets[ref.Partition] = budget
	}
	if budget.limit != limit {
		budget.limiter.SetLimit(rate.Limit(limit))
		budget.limit = limit
	}
	if budget.limiter.Burst() < cost {
		budget.limiter.SetBurst(cost)
	}
	s.budgetMu.Unlock()
	return budget.limiter.AllowN(time.Now(), cost)
}

func groupForRef(ref GroupRef) Group {
	if ref.File == nil || len(ref.File.Groups) == 0 {
		return Group{Partition: ref.Partition, Name: ref.Group}
	}
	group := ref.File.Groups[0]
	if group.Partition == "" {
		group.Partition = ref.Partition
	}
	return group
}

// jitter spreads group evaluations within the first 10% of the interval.
func jitter(key string, interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	hasher := fnv.New32a()
	_, _ = hasher.Write([]byte(key))
	spread := interval / 10
	if spread < time.Millisecond {
		return 0
	}
	return time.Duration(hasher.Sum32()%uint32(spread/time.Millisecond)) * time.Millisecond
}
