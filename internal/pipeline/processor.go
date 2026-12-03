package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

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

	runMu         sync.Mutex
	freeGroupMu   sync.Mutex
	materialMu    sync.Mutex
	materialLocks map[int64]*materialLockEntry
	notifyCh      chan struct{}

	lifecycleMu         sync.Mutex
	cancel              context.CancelFunc
	wg                  sync.WaitGroup
	onSelectionPromoted func()
}

type materialLockEntry struct {
	mu   sync.Mutex
	refs int
}

// NewProcessor creates a per-item selection pipeline processor.
func NewProcessor(st *store.Store, gw *llm.Gateway, clk clock.Clock) *Processor {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &Processor{
		store:         st,
		gateway:       gw,
		clk:           clk,
		materialLocks: make(map[int64]*materialLockEntry),
		notifyCh:      make(chan struct{}, 1),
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
				startedWall := time.Now()
				startedAt := p.clk.Now()
				summary, err := p.ProcessPending(runCtx)
				if err != nil && runCtx.Err() == nil {
					log.Printf("pipeline worker error: %v", err)
				}
				if runCtx.Err() == nil && (err != nil || summary.ProcessedMaterials > 0 || summary.Selected > 0 || summary.GroupedEvents > 0 || summary.HeatGrouped > 0 || summary.BudgetTripped) {
					status := domain.JobRunStatusSuccess
					errSummary := ""
					if err != nil {
						status = domain.JobRunStatusFailed
						errSummary = err.Error()
					}
					_, _ = p.store.RecordJobRun(runCtx, domain.JobRunLog{
						JobType:        domain.JobTypePipeline,
						TriggerMode:    domain.JobTriggerScheduled,
						Status:         status,
						StartedAt:      startedAt,
						FinishedAt:     p.clk.Now(),
						DurationMS:     time.Since(startedWall).Milliseconds(),
						ProcessedCount: summary.ProcessedMaterials,
						Detail:         fmt.Sprintf("处理 %d 条资料，精选 %d 条，事件归组 %d，热度归组 %d", summary.ProcessedMaterials, summary.Selected, summary.GroupedEvents, summary.HeatGrouped),
						ErrorSummary:   errSummary,
					})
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

// SetOnSelectionPromoted registers a callback invoked whenever ProcessPending promotes one or more 精选 items.
func (p *Processor) SetOnSelectionPromoted(fn func()) {
	p.lifecycleMu.Lock()
	p.onSelectionPromoted = fn
	p.lifecycleMu.Unlock()
}

const pendingBatchSize = 200

type stepOutcome int

const (
	outcomeContinue stepOutcome = iota
	outcomeStopBatch
	outcomeBudgetTripped
)

// ProcessPending synchronously drains free heat-driven grouping, per-item selections,
// heat-driven threshold qualifications, and cross-domain discovery in bounded batches.
// Zero-cost heat-driven grouping always runs even when 预算熔断 is active; all paid model
// stages stop immediately when the monthly budget circuit breaker is tripped.
func (p *Processor) ProcessPending(ctx context.Context) (domain.PipelineRunSummary, error) {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	var summary domain.PipelineRunSummary
	defer func() {
		if summary.Selected > 0 {
			p.lifecycleMu.Lock()
			cb := p.onSelectionPromoted
			p.lifecycleMu.Unlock()
			if cb != nil {
				cb()
			}
		}
	}()

	now := p.clk.Now()
	if expiredCount, expErr := p.store.MarkExpiredMaterials(ctx, now); expErr != nil {
		return summary, fmt.Errorf("mark expired materials before pipeline run: %w", expErr)
	} else if expiredCount > 0 {
		_, _ = p.store.RecordJobRun(ctx, domain.JobRunLog{
			JobType:        domain.JobTypeExpiry,
			TriggerMode:    domain.JobTriggerScheduled,
			Status:         domain.JobRunStatusSuccess,
			StartedAt:      now,
			FinishedAt:     p.clk.Now(),
			DurationMS:     0,
			ProcessedCount: expiredCount,
			Detail:         "处理前自动标记超 72 小时未处理资料为过期资料",
		})
	}

	budgetNow := p.clk.Now()
	budget, err := p.store.GetBudgetStatus(ctx, budgetNow)
	if err != nil {
		return summary, err
	}

	// Phase 0: Zero-cost free vector/lexical grouping for ungrouped 热度驱动 资料 (always runs, even during 预算熔断).
	if err := p.groupPendingHeatDrivenMaterialsFree(ctx, budget.Tripped, &summary); err != nil {
		return summary, err
	}

	if budget.Tripped {
		summary.BudgetTripped = true
		return summary, nil
	}

	var afterID int64
perItemLoop:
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
				// Unconfigured prescreen/score/write for per_item should not starve independent 热度驱动 work.
				break perItemLoop
			}
			if err != nil {
				log.Printf("pipeline material %d error: %v", item.Material.ID, err)
			}
		}

		if len(pending) < pendingBatchSize {
			break
		}
	}

	// Re-sweep ungrouped 热度驱动 资料 whose shared 逐条评分 prescreens all blocked/unknown.
	if err := p.groupPendingHeatDrivenMaterialsFree(ctx, false, &summary); err != nil {
		return summary, err
	}

	// Phase 2: Evaluate 热度驱动 events reaching 48h independent 信源 threshold -> member review -> 代表资料 -> blind score & write -> cross-domain prescreen.
	outcome, err := p.processHeatDrivenEvents(ctx, &summary)
	if err != nil {
		return summary, err
	}
	switch outcome {
	case outcomeBudgetTripped:
		summary.BudgetTripped = true
		return summary, nil
	case outcomeStopBatch:
		return summary, nil
	}

	// Phase 3: Resume any pending/scored cross-domain 逐条评分 selections interrupted by 预算熔断 or transient errors.
	outcome, err = p.processPendingCrossDomainSelections(ctx, &summary)
	if err != nil {
		return summary, err
	}
	if outcome == outcomeBudgetTripped {
		summary.BudgetTripped = true
	}

	return summary, nil
}

func (p *Processor) processMaterial(ctx context.Context, item store.PendingMaterial, summary *domain.PipelineRunSummary) (stepOutcome, error) {
	mat := item.Material

	// Load existing selections first so interests locked by 人工修正 are skipped before prescreening.
	existingSelections, err := p.store.ListSelectionsForMaterial(ctx, mat.ID)
	if err != nil {
		return outcomeContinue, err
	}
	lockedInterests := make(map[int64]struct{}, len(existingSelections))
	for _, sel := range existingSelections {
		if sel.ManualLocked {
			lockedInterests[sel.InterestID] = struct{}{}
		}
	}

	// 过期资料在任何一次付费调用之前用当前时钟复核一次：后台 pass 可能带着几秒前采样的
	// 时钟在运行，而这期间资料可能已经跨过 72 小时窗口。
	if mat.IsExpiredAt(p.clk.Now()) {
		summary.ExpiredSkipped++
		return outcomeContinue, nil
	}

	// Stage 1: Prescreen any mounted enabled per_item interests that do not yet have a verdict
	// and are not locked by 人工修正.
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
		if _, locked := lockedInterests[it.ID]; locked {
			continue
		}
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
				fallback := buildUnknownPrescreenRecords(mat.ID, toPrescreen, "预筛输出校验失败")
				if saveErr := p.store.SavePrescreenResults(ctx, mat.ID, fallback, p.clk.Now()); saveErr != nil {
					return outcomeContinue, saveErr
				}
				log.Printf("pipeline material %d prescreen output invalid, recorded UNKNOWN: %v", mat.ID, err)
			} else {
				return outcomeContinue, err
			}
		} else {
			recs := prescreenDecisionsToRecords(mat.ID, decisions)
			if err := p.store.SavePrescreenResults(ctx, mat.ID, recs, p.clk.Now()); err != nil {
				return outcomeContinue, err
			}
			summary.Prescreened++
		}
	}

	// Stage 2: Global event grouping for prescreen-passed unlocked materials (if event_group model is configured).
	// On transient grouping failure, defer scoring/writing so the next pass retries grouping & dedup safely.
	selections, err := p.store.ListSelectionsForMaterial(ctx, mat.ID)
	if err != nil {
		return outcomeContinue, err
	}

	hasUnlockedSelection := false
	for _, sel := range selections {
		if !sel.ManualLocked {
			hasUnlockedSelection = true
			break
		}
	}

	var grouping *domain.MaterialEventGrouping
	if hasUnlockedSelection {
		var outcome stepOutcome
		grouping, outcome, err = p.groupMaterialEvent(ctx, mat, summary)
		if outcome != outcomeContinue {
			return outcome, nil
		}
		if err != nil {
			return outcomeContinue, err
		}
	}

	// Stage 3 & 4: Isolate each mounted interest so one failing interest never blocks sibling interests.
	for _, sel := range selections {
		if sel.ManualLocked {
			continue
		}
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

func (p *Processor) dedupSelectionIfEventAlreadySelected(
	ctx context.Context,
	eventID, materialID, interestID int64,
	reason string,
	summary *domain.PipelineRunSummary,
) (bool, error) {
	if eventID <= 0 {
		return false, nil
	}
	alreadySelected, err := p.store.HasSelectedMaterialInEvent(ctx, eventID, interestID)
	if err != nil {
		return false, err
	}
	if !alreadySelected {
		return false, nil
	}
	if err := p.store.MarkSelectionDeduped(ctx, materialID, interestID, reason, p.clk.Now()); err != nil {
		return false, err
	}
	summary.Deduped++
	return true, nil
}

func buildUnknownPrescreenRecords(materialID int64, interests []domain.Interest, reason string) []domain.PrescreenRecord {
	out := make([]domain.PrescreenRecord, 0, len(interests))
	for _, it := range interests {
		out = append(out, domain.PrescreenRecord{
			MaterialID: materialID,
			InterestID: it.ID,
			Verdict:    domain.PrescreenUnknown,
			Reason:     reason,
		})
	}
	return out
}

func prescreenDecisionsToRecords(materialID int64, decisions []llm.PrescreenDecision) []domain.PrescreenRecord {
	out := make([]domain.PrescreenRecord, 0, len(decisions))
	for _, d := range decisions {
		out = append(out, domain.PrescreenRecord{
			MaterialID: materialID,
			InterestID: d.InterestID,
			Verdict:    d.Verdict,
			Reason:     d.Reason,
		})
	}
	return out
}

func (p *Processor) processSelection(
	ctx context.Context,
	mat domain.Material,
	it domain.Interest,
	sel domain.MaterialSelection,
	grouping *domain.MaterialEventGrouping,
	summary *domain.PipelineRunSummary,
) stepOutcome {
	if sel.ManualLocked {
		return outcomeContinue
	}
	// 过期资料绝不再进入付费的评分与写作。这里是评分/写作调用的唯一出口，把复核放在
	// 这一层，就不必依赖每个调用方各自记得复核：后台 pass 带进来的时钟可能已过期，
	// 跨领域的待评分选择也可能在被标记为过期之后才轮到。
	if mat.IsExpiredAt(p.clk.Now()) {
		summary.ExpiredSkipped++
		return outcomeContinue
	}
	// Per-interest event deduplication:
	// If this material is a SAME_OCCURRENCE of an event that already has a 精选 in this 关注领域,
	// keep it attached to the global 事件 without producing a duplicate 精选 (including resumed 'scored' items).
	// SAME_STORY progressions intentionally bypass this dedup so follow-ups surface in the list.
	if (sel.Status == domain.SelectionStatusPending || sel.Status == domain.SelectionStatusScored) &&
		grouping != nil &&
		grouping.EventID != nil &&
		grouping.Relation == domain.EventRelationSameOccurrence {
		deduped, err := p.dedupSelectionIfEventAlreadySelected(
			ctx, *grouping.EventID, mat.ID, it.ID,
			"同一事件在本关注领域已有精选，同次报道仅归入事件", summary,
		)
		if err != nil {
			log.Printf("pipeline check/mark event dedup (%d,%d): %v", *grouping.EventID, it.ID, err)
			return outcomeContinue
		}
		if deduped {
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
