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
				if _, err := p.RefreshHeatSnapshots(runCtx); err != nil && runCtx.Err() == nil {
					log.Printf("heat snapshot refresh error: %v", err)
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

const pendingBatchSize = 200

type stepOutcome int

const (
	outcomeContinue stepOutcome = iota
	outcomeStopBatch
	outcomeBudgetTripped
)

// ProcessPending synchronously drains all pending per-item materials in bounded batches until the queue
// is empty, a required model step is not configured, or the monthly budget circuit breaker trips.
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

	var afterID int64
	for {
		pending, err := p.store.ListPendingPerItemMaterials(ctx, afterID, pendingBatchSize)
		if err != nil {
			return summary, err
		}
		if len(pending) == 0 {
			break
		}

		for _, item := range pending {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			afterID = item.Material.ID
			summary.ProcessedMaterials++

			outcome, err := p.processMaterial(ctx, item, &summary)
			switch outcome {
			case outcomeBudgetTripped:
				summary.BudgetTripped = true
				return summary, nil
			case outcomeStopBatch:
				return summary, nil
			}
			if err != nil {
				log.Printf("pipeline material %d error: %v", item.Material.ID, err)
			}
		}

		if len(pending) < pendingBatchSize {
			break
		}
	}

	// Also group materials mounted solely to heat_driven interests when event_group is configured.
	if outcome, err := p.processHeatDrivenGrouping(ctx, &summary); err != nil {
		return summary, err
	} else if outcome == outcomeBudgetTripped {
		summary.BudgetTripped = true
		return summary, nil
	}

	return summary, nil
}

func (p *Processor) processHeatDrivenGrouping(ctx context.Context, summary *domain.PipelineRunSummary) (stepOutcome, error) {
	groupCfg, err := p.store.GetModelConfig(ctx, domain.ModelStepEventGroup)
	if err != nil || !groupCfg.Ready() {
		return outcomeContinue, err
	}

	var afterID int64
	for {
		mats, err := p.store.ListUngroupedHeatDrivenMaterials(ctx, afterID, pendingBatchSize)
		if err != nil {
			return outcomeContinue, err
		}
		if len(mats) == 0 {
			return outcomeContinue, nil
		}
		for _, mat := range mats {
			if ctx.Err() != nil {
				return outcomeContinue, ctx.Err()
			}
			afterID = mat.ID
			summary.ProcessedMaterials++
			_, outcome, gErr := p.groupMaterialEvent(ctx, mat, summary)
			if outcome != outcomeContinue {
				return outcome, nil
			}
			if gErr != nil {
				log.Printf("pipeline heat_driven material %d grouping error: %v", mat.ID, gErr)
			}
		}
		if len(mats) < pendingBatchSize {
			return outcomeContinue, nil
		}
	}
}

func (p *Processor) processMaterial(ctx context.Context, item store.PendingMaterial, summary *domain.PipelineRunSummary) (stepOutcome, error) {
	mat := item.Material

	// Stage 1: Prescreen any mounted enabled per_item interests that do not yet have a verdict.
	existingPrescreens, err := p.store.ListPrescreensForMaterial(ctx, mat.ID)
	if err != nil {
		return outcomeContinue, err
	}
	prescreenedSet := make(map[int64]domain.PrescreenRecord, len(existingPrescreens))
	for _, rec := range existingPrescreens {
		prescreenedSet[rec.InterestID] = rec
	}

	toPrescreen := make([]domain.Interest, 0, len(item.PerItemInterests))
	interestByID := make(map[int64]domain.Interest, len(item.PerItemInterests))
	for _, it := range item.PerItemInterests {
		interestByID[it.ID] = it
		if _, done := prescreenedSet[it.ID]; !done {
			toPrescreen = append(toPrescreen, it)
		}
	}

	if len(toPrescreen) > 0 {
		decisions, err := p.gateway.Prescreen(ctx, mat, toPrescreen)
		if err != nil {
			if outcome, handled := classifyBatchStopError(err); handled {
				return outcome, nil
			}
			if errors.Is(err, llm.ErrInvalidModelOutput) {
				// Persist UNKNOWN so malformed/injected prescreen output does not infinitely re-bill.
				fallback := make([]domain.PrescreenRecord, 0, len(toPrescreen))
				for _, it := range toPrescreen {
					fallback = append(fallback, domain.PrescreenRecord{
						MaterialID: mat.ID,
						InterestID: it.ID,
						Verdict:    domain.PrescreenUnknown,
						Reason:     "预筛输出校验失败",
					})
				}
				if saveErr := p.store.SavePrescreenResults(ctx, mat.ID, fallback, p.clk.Now()); saveErr != nil {
					return outcomeContinue, saveErr
				}
				log.Printf("pipeline material %d prescreen output invalid, recorded UNKNOWN: %v", mat.ID, err)
			} else {
				return outcomeContinue, err
			}
		} else {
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
				return outcomeContinue, err
			}
			summary.Prescreened++
		}
	}

	// Stage 2: Global event grouping for prescreen-passed materials (if event_group model is configured).
	selections, err := p.store.ListSelectionsForMaterial(ctx, mat.ID)
	if err != nil {
		return outcomeContinue, err
	}

	var grouping *domain.MaterialEventGrouping
	if len(selections) > 0 {
		var outcome stepOutcome
		grouping, outcome, err = p.groupMaterialEvent(ctx, mat, summary)
		if outcome != outcomeContinue {
			return outcome, nil
		}
		if err != nil {
			log.Printf("pipeline material %d event grouping error: %v", mat.ID, err)
		}
	}

	// Stage 3 & 4: Isolate each mounted interest so one failing interest never blocks sibling interests.
	for _, sel := range selections {
		it, active := interestByID[sel.InterestID]
		if !active {
			continue
		}
		if outcome := p.processSelection(ctx, mat, it, sel, grouping, summary); outcome != outcomeContinue {
			return outcome, nil
		}
	}

	return outcomeContinue, nil
}

func (p *Processor) processSelection(
	ctx context.Context,
	mat domain.Material,
	it domain.Interest,
	sel domain.MaterialSelection,
	grouping *domain.MaterialEventGrouping,
	summary *domain.PipelineRunSummary,
) stepOutcome {
	// Per-interest event deduplication:
	// If this material is a SAME_OCCURRENCE of an event that already has a 精选 in this 关注领域,
	// keep it attached to the global 事件 without producing a duplicate 精选.
	// SAME_STORY progressions intentionally bypass this dedup so follow-ups surface in the list.
	if sel.Status == domain.SelectionStatusPending &&
		grouping != nil &&
		grouping.EventID != nil &&
		grouping.Relation == domain.EventRelationSameOccurrence {
		alreadySelected, err := p.store.HasSelectedMaterialInEvent(ctx, *grouping.EventID, it.ID)
		if err != nil {
			log.Printf("pipeline check event dedup (%d,%d): %v", *grouping.EventID, it.ID, err)
		} else if alreadySelected {
			if err := p.store.MarkSelectionDeduped(ctx, mat.ID, it.ID, "同一事件在本关注领域已有精选，同次报道仅归入事件", p.clk.Now()); err != nil {
				log.Printf("pipeline mark deduped (%d,%d): %v", mat.ID, it.ID, err)
			} else {
				summary.Deduped++
			}
			return outcomeContinue
		}
	}

	blindIn := llm.BlindMaterialInput{
		MaterialID:      mat.ID,
		InterestID:      it.ID,
		InterestName:    it.Name,
		SelectionPrompt: it.SelectionPrompt,
		Title:           mat.Title,
		Body:            mat.Body,
	}
	threshold := it.ThresholdForTier(mat.SourceTier)

	// Dual independent blind scoring (attempt 1 and attempt 2).
	if sel.Status == domain.SelectionStatusPending {
		for _, attempt := range []int{1, 2} {
			if (attempt == 1 && sel.Score1 != nil) || (attempt == 2 && sel.Score2 != nil) {
				continue
			}
			dec, err := p.gateway.ScoreBlind(ctx, blindIn, attempt)
			if err != nil {
				return p.handleSelectionError(ctx, mat.ID, it.ID, err)
			}
			sel, err = p.store.SaveScoreAttempt(ctx, mat.ID, it.ID, attempt, dec.Score, dec.Reason, threshold, p.clk.Now())
			if err != nil {
				log.Printf("pipeline save score (%d,%d): %v", mat.ID, it.ID, err)
				return outcomeContinue
			}
		}
		summary.Scored++
		if sel.Status == domain.SelectionStatusRejected {
			summary.Rejected++
			return outcomeContinue
		}
	}

	// Chinese writing for threshold-passing selections.
	if sel.Status == domain.SelectionStatusScored {
		written, err := p.gateway.WriteChinese(ctx, blindIn)
		if err != nil {
			return p.handleSelectionError(ctx, mat.ID, it.ID, err)
		}
		if _, err := p.store.SaveSelectionWriting(ctx, mat.ID, it.ID, written.ZhTitle, written.ZhSummary, written.SelectionReason, p.clk.Now()); err != nil {
			log.Printf("pipeline save writing (%d,%d): %v", mat.ID, it.ID, err)
			return outcomeContinue
		}
		summary.Selected++
	}
	return outcomeContinue
}

func classifyBatchStopError(err error) (stepOutcome, bool) {
	switch {
	case errors.Is(err, llm.ErrBudgetTripped):
		return outcomeBudgetTripped, true
	case errors.Is(err, llm.ErrModelNotConfigured):
		return outcomeStopBatch, true
	default:
		return outcomeContinue, false
	}
}

func (p *Processor) handleSelectionError(ctx context.Context, materialID, interestID int64, err error) stepOutcome {
	if outcome, handled := classifyBatchStopError(err); handled {
		return outcome
	}
	if errors.Is(err, llm.ErrInvalidModelOutput) {
		// Persist terminal failed state to stop infinite re-billing of poison-pill outputs.
		if recErr := p.store.RecordSelectionFailure(ctx, materialID, interestID, err.Error(), p.clk.Now()); recErr != nil {
			log.Printf("pipeline record selection failure (%d,%d): %v", materialID, interestID, recErr)
		}
		log.Printf("pipeline selection (%d,%d) marked failed on invalid output: %v", materialID, interestID, err)
		return outcomeContinue
	}
	log.Printf("pipeline selection (%d,%d) transient error: %v", materialID, interestID, err)
	return outcomeContinue
}
