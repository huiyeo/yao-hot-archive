package pipeline

import (
	"context"
	"errors"
	"log"
	"sync"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/llm"
	"github.com/huiyeo/yao-hot/internal/store"
)

// Processor drives the per-item selection queue: 预筛 -> 盲评两次独立评分 -> 门槛判定 -> 中文写作.
// It obeys the monthly budget circuit breaker and resumes cleanly from the exact checkpoint.
type Processor struct {
	store   *store.Store
	gateway *llm.Gateway
	clk     clock.Clock

	runMu    sync.Mutex
	notifyCh chan struct{}

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	wg          sync.WaitGroup
}

// NewProcessor creates a per-item selection pipeline processor.
func NewProcessor(st *store.Store, gw *llm.Gateway, clk clock.Clock) *Processor {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &Processor{
		store:    st,
		gateway:  gw,
		clk:      clk,
		notifyCh: make(chan struct{}, 1),
	}
}

// Start launches a lightweight event-driven background worker that drains pending materials when triggered.
func (p *Processor) Start(ctx context.Context) {
	p.lifecycleMu.Lock()
	if p.cancel != nil {
		p.lifecycleMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	p.wg.Add(1)
	p.lifecycleMu.Unlock()

	go func() {
		defer p.wg.Done()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-p.notifyCh:
				if _, err := p.ProcessPending(runCtx); err != nil && runCtx.Err() == nil {
					log.Printf("pipeline worker error: %v", err)
				}
			}
		}
	}()
}

// Stop cancels the background worker and waits for any in-flight pass to exit.
func (p *Processor) Stop() {
	p.lifecycleMu.Lock()
	cancel := p.cancel
	p.cancel = nil
	p.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	p.wg.Wait()
}

// Trigger requests a non-blocking background pass over pending per-item materials.
func (p *Processor) Trigger() {
	select {
	case p.notifyCh <- struct{}{}:
	default:
	}
}

// ProcessPending synchronously drains all pending per-item materials until the queue is empty,
// a required model step is not configured, or the monthly budget circuit breaker trips.
func (p *Processor) ProcessPending(ctx context.Context) (domain.PipelineRunSummary, error) {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	var summary domain.PipelineRunSummary

	budget, err := p.store.GetBudgetStatus(ctx, p.clk.Now())
	if err != nil {
		return summary, err
	}
	if budget.Tripped {
		summary.BudgetTripped = true
		return summary, nil
	}

	pending, err := p.store.ListPendingPerItemMaterials(ctx, 200)
	if err != nil {
		return summary, err
	}

	for _, item := range pending {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		summary.ProcessedMaterials++

		tripped, err := p.processMaterial(ctx, item, &summary)
		if tripped {
			summary.BudgetTripped = true
			return summary, nil
		}
		if err != nil {
			if errors.Is(err, llm.ErrModelNotConfigured) {
				// Quietly wait until the owner configures the required step model.
				return summary, nil
			}
			log.Printf("pipeline material %d error: %v", item.Material.ID, err)
			continue
		}
	}
	return summary, nil
}

func (p *Processor) processMaterial(ctx context.Context, item store.PendingMaterial, summary *domain.PipelineRunSummary) (bool, error) {
	mat := item.Material

	// Stage 1: Prescreen any mounted enabled per_item interests that do not yet have a verdict.
	existingPrescreens, err := p.store.ListPrescreensForMaterial(ctx, mat.ID)
	if err != nil {
		return false, err
	}
	prescreenedSet := make(map[int64]domain.PrescreenRecord, len(existingPrescreens))
	for _, rec := range existingPrescreens {
		prescreenedSet[rec.InterestID] = rec
	}

	toPrescreen := make([]domain.Interest, 0, len(item.PerItemInterest))
	interestByID := make(map[int64]domain.Interest, len(item.PerItemInterest))
	for _, it := range item.PerItemInterest {
		interestByID[it.ID] = it
		if _, done := prescreenedSet[it.ID]; !done {
			toPrescreen = append(toPrescreen, it)
		}
	}

	if len(toPrescreen) > 0 {
		decisions, err := p.gateway.Prescreen(ctx, mat, toPrescreen)
		if err != nil {
			if errors.Is(err, llm.ErrBudgetTripped) {
				return true, nil
			}
			return false, err
		}
		recs := make([]domain.PrescreenRecord, 0, len(decisions))
		for _, d := range decisions {
			recs = append(recs, domain.PrescreenRecord{
				MaterialID: mat.ID,
				InterestID: d.InterestID,
				Verdict:    d.Verdict,
				Reason:     d.Reason,
			})
		}
		if err := p.store.SavePrescreenResults(ctx, mat.ID, recs, p.clk.Now()); err != nil {
			return false, err
		}
		summary.Prescreened++
	}

	// Stage 2 & 3: For each PASS interest selection still pending/scored, run dual blind scoring and Chinese writing.
	selections, err := p.store.ListSelectionsForMaterial(ctx, mat.ID)
	if err != nil {
		return false, err
	}

	for _, sel := range selections {
		it, active := interestByID[sel.InterestID]
		if !active {
			continue
		}
		threshold := it.ThresholdForTier(mat.SourceTier)

		// Dual independent blind scoring (attempt 1, then attempt 2).
		if sel.Status == domain.SelectionStatusPending {
			if sel.Score1 == nil {
				dec, err := p.gateway.ScoreBlind(ctx, mat.ID, it.ID, it.Name, it.SelectionPrompt, mat.Title, mat.Body, 1)
				if err != nil {
					if errors.Is(err, llm.ErrBudgetTripped) {
						return true, nil
					}
					return false, err
				}
				sel, err = p.store.SaveScoreAttempt(ctx, mat.ID, it.ID, 1, dec.Score, dec.Reason, threshold, p.clk.Now())
				if err != nil {
					return false, err
				}
			}
			if sel.Score2 == nil {
				dec, err := p.gateway.ScoreBlind(ctx, mat.ID, it.ID, it.Name, it.SelectionPrompt, mat.Title, mat.Body, 2)
				if err != nil {
					if errors.Is(err, llm.ErrBudgetTripped) {
						return true, nil
					}
					return false, err
				}
				sel, err = p.store.SaveScoreAttempt(ctx, mat.ID, it.ID, 2, dec.Score, dec.Reason, threshold, p.clk.Now())
				if err != nil {
					return false, err
				}
			}
			summary.Scored++
			if sel.Status == domain.SelectionStatusRejected {
				summary.Rejected++
				continue
			}
		}

		// Chinese writing for threshold-passing selections.
		if sel.Status == domain.SelectionStatusScored {
			written, err := p.gateway.WriteChinese(ctx, mat.ID, it.ID, it.Name, it.SelectionPrompt, mat.Title, mat.Body)
			if err != nil {
				if errors.Is(err, llm.ErrBudgetTripped) {
					return true, nil
				}
				return false, err
			}
			if _, err := p.store.SaveSelectionWriting(ctx, mat.ID, it.ID, written.ZhTitle, written.ZhSummary, written.SelectionReason, p.clk.Now()); err != nil {
				return false, err
			}
			summary.Selected++
		}
	}

	return false, nil
}
