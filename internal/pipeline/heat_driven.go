package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/llm"
	"github.com/huiyeo/yao-hot/internal/store"
	"github.com/huiyeo/yao-hot/internal/vector"
)

const (
	// Thresholds for zero-cost automatic event grouping in 热度驱动 关注领域 (ADR-0005).
	heatAutoGroupVectorThreshold  = 0.78
	heatAutoGroupLexicalThreshold = 0.35
	// Cap member count sent to a single member review prompt to bound memory and tokens (ADR-0003).
	maxMemberReviewPromptCount = 24
	// Sub-batch size for amortized 14-day candidate scanning during batch free grouping.
	freeGroupScanBatchSize = 25
)

// lockMaterial serializes embed + free-grouping work for a single 资料 ID so ingest callbacks
// and background pipeline passes never race to group a material before its free embedding is persisted.
func (p *Processor) lockMaterial(materialID int64) func() {
	p.materialMu.Lock()
	entry, ok := p.materialLocks[materialID]
	if !ok {
		entry = &materialLockEntry{}
		p.materialLocks[materialID] = entry
	}
	entry.refs++
	p.materialMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		p.materialMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(p.materialLocks, materialID)
		}
		p.materialMu.Unlock()
	}
}

// OnMaterialPersisted runs free post-ingest enrichment for each newly inserted 资料:
// 1. Compute and persist the free embedding vector (never charges paid budget).
// 2. For 资料 mounted exclusively to 热度驱动 关注领域 (or dual-mounted during 预算熔断),
//    immediately group into a recent 14-day global 事件 via vector similarity (or lexical fallback)
//    with zero paid model calls.
func (p *Processor) OnMaterialPersisted(ctx context.Context, mat domain.Material) {
	if mat.ID <= 0 {
		return
	}
	shouldFreeGroup, err := p.shouldFreeGroupOnIngest(ctx, mat.SourceID)
	if err != nil {
		log.Printf("check heat_driven source for material %d: %v", mat.ID, err)
		unlock := p.lockMaterial(mat.ID)
		p.EmbedMaterial(ctx, mat)
		unlock()
		return
	}
	if !shouldFreeGroup {
		unlock := p.lockMaterial(mat.ID)
		p.EmbedMaterial(ctx, mat)
		unlock()
		return
	}
	if _, err := p.ensureEmbeddedAndGroupHeatDrivenFree(ctx, mat); err != nil {
		log.Printf("free heat_driven grouping for material %d failed: %v", mat.ID, err)
	}
}

func (p *Processor) shouldFreeGroupOnIngest(ctx context.Context, sourceID int64) (bool, error) {
	heatOnly, err := p.store.IsHeatDrivenOnlySource(ctx, sourceID)
	if err != nil {
		return false, err
	}
	if heatOnly {
		return true, nil
	}
	// During 预算熔断, dual-mounted 热度驱动 sources also group immediately without waiting for paused 预筛.
	hasHeat, err := p.store.HasEnabledHeatDrivenInterest(ctx, sourceID)
	if err != nil || !hasHeat {
		return false, err
	}
	budget, err := p.store.GetBudgetStatus(ctx, p.clk.Now())
	if err != nil {
		return false, err
	}
	return budget.Tripped, nil
}

// groupPendingHeatDrivenMaterialsFree sweeps any ungrouped 热度驱动 资料 in bounded batches using
// ONLY free vector similarity / lexical overlap, amortizing the 14-day candidate scan per sub-batch
// (ADR-0003). It intentionally runs even during 预算熔断.
func (p *Processor) groupPendingHeatDrivenMaterialsFree(ctx context.Context, budgetTripped bool, summary *domain.PipelineRunSummary) error {
	var afterID int64
	for {
		batch, err := p.store.ListUngroupedHeatDrivenMaterials(ctx, afterID, pendingBatchSize, budgetTripped)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}

		for start := 0; start < len(batch); start += freeGroupScanBatchSize {
			end := start + freeGroupScanBatchSize
			if end > len(batch) {
				end = len(batch)
			}
			chunk := batch[start:end]
			for _, mat := range chunk {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				afterID = mat.ID
				// Ensure free embedding exists before acquiring freeGroupMu for the chunk.
				unlock := p.lockMaterial(mat.ID)
				if vec, _, embErr := p.store.GetMaterialEmbedding(ctx, mat.ID); embErr == nil && len(vec) == 0 {
					p.EmbedMaterial(ctx, mat)
				}
				unlock()
			}

			if err := p.groupHeatDrivenChunkFree(ctx, chunk, summary); err != nil {
				return err
			}
		}

		if len(batch) < pendingBatchSize {
			return nil
		}
	}
}

type cachedFreeCandidate struct {
	cand  domain.EventCandidate
	count int
}

func (p *Processor) groupHeatDrivenChunkFree(ctx context.Context, chunk []domain.Material, summary *domain.PipelineRunSummary) error {
	p.freeGroupMu.Lock()
	defer p.freeGroupMu.Unlock()

	now := p.clk.Now()
	cutoff := now.Add(-time.Duration(domain.EventRecallWindowDays) * 24 * time.Hour)
	recent, err := p.store.ListRecentEventCandidates(ctx, cutoff)
	if err != nil {
		return err
	}
	cache := make([]cachedFreeCandidate, len(recent))
	for i, c := range recent {
		cnt := 0
		if len(c.EmbeddingVector) > 0 {
			cnt = 1
		}
		cache[i] = cachedFreeCandidate{cand: c, count: cnt}
	}

	for _, mat := range chunk {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		grouped, err := p.groupSingleMaterialWithCacheLocked(ctx, mat, &cache, now)
		if err != nil {
			log.Printf("free heat_driven grouping for material %d failed: %v", mat.ID, err)
			continue
		}
		if grouped {
			summary.HeatGrouped++
			summary.GroupedEvents++
		}
	}
	return nil
}

// ensureEmbeddedAndGroupHeatDrivenFree guarantees that a 热度驱动 资料 computes its free embedding
// (if configured and not yet saved) before matching against 14-day global 事件 via vector similarity
// or lexical overlap fallback. It NEVER calls any paid chat model.
func (p *Processor) ensureEmbeddedAndGroupHeatDrivenFree(ctx context.Context, mat domain.Material) (bool, error) {
	unlock := p.lockMaterial(mat.ID)
	defer unlock()

	if existing, err := p.store.GetMaterialEventGrouping(ctx, mat.ID); err != nil {
		return false, err
	} else if existing != nil {
		return false, nil
	}

	matVec, _, err := p.store.GetMaterialEmbedding(ctx, mat.ID)
	if err != nil {
		return false, err
	}
	if len(matVec) == 0 {
		p.EmbedMaterial(ctx, mat)
	}

	p.freeGroupMu.Lock()
	defer p.freeGroupMu.Unlock()

	now := p.clk.Now()
	cutoff := now.Add(-time.Duration(domain.EventRecallWindowDays) * 24 * time.Hour)
	recent, err := p.store.ListRecentEventCandidates(ctx, cutoff)
	if err != nil {
		return false, err
	}
	cache := make([]cachedFreeCandidate, len(recent))
	for i, c := range recent {
		cache[i] = cachedFreeCandidate{cand: c, count: 1}
	}
	return p.groupSingleMaterialWithCacheLocked(ctx, mat, &cache, now)
}

func (p *Processor) groupSingleMaterialWithCacheLocked(
	ctx context.Context,
	mat domain.Material,
	cache *[]cachedFreeCandidate,
	now time.Time,
) (bool, error) {
	if existing, err := p.store.GetMaterialEventGrouping(ctx, mat.ID); err != nil {
		return false, err
	} else if existing != nil {
		return false, nil
	}

	matVec, matModel, err := p.store.GetMaterialEmbedding(ctx, mat.ID)
	if err != nil {
		return false, err
	}

	bestIdx, best, matched := findBestFreeEventCandidate(mat, matVec, matModel, *cache)
	if matched {
		modeLabel := "向量"
		if best.RecallMode == domain.RecallModeLexical {
			modeLabel = "词面重合度"
		}
		_, err := p.store.AttachMaterialToEvent(ctx, store.EventGroupingWrite{
			Material:        mat,
			EventID:         best.ID,
			Relation:        domain.EventRelationSameOccurrence,
			EmbeddingModel:  matModel,
			EmbeddingVector: matVec,
			RecallMode:      best.RecallMode,
			Reviewed:        false,
			Reason:          fmt.Sprintf("热度驱动免付费%s归组（相似度 %.2f）", modeLabel, best.Similarity),
			Now:             now,
		})
		if err != nil {
			return false, err
		}
		// Update in-memory centroid cache so subsequent materials in the same chunk see fresh state.
		entry := &(*cache)[bestIdx]
		if len(matVec) > 0 && matModel != "" {
			if entry.cand.EmbeddingModel == matModel && len(entry.cand.EmbeddingVector) == len(matVec) {
				entry.cand.EmbeddingVector = vector.RunningMean(entry.cand.EmbeddingVector, entry.count, matVec)
				entry.count++
			} else {
				entry.cand.EmbeddingModel = matModel
				entry.cand.EmbeddingVector = matVec
				entry.count = 1
			}
		}
		if mat.CollectedAt.After(entry.cand.LastActivityAt) {
			entry.cand.LastActivityAt = mat.CollectedAt
		}
		return true, nil
	}

	recallMode := domain.RecallModeNone
	if len(*cache) > 0 {
		if len(matVec) > 0 && matModel != "" {
			recallMode = domain.RecallModeVector
		} else {
			recallMode = domain.RecallModeLexical
		}
	}
	saved, err := p.store.CreateEventWithMaterial(ctx, store.EventGroupingWrite{
		Material:        mat,
		Title:           mat.Title,
		EmbeddingModel:  matModel,
		EmbeddingVector: matVec,
		RecallMode:      recallMode,
		Reviewed:        false,
		Reason:          "热度驱动免付费初建事件",
		Now:             now,
	})
	if err != nil {
		return false, err
	}
	if saved.EventID != nil {
		*cache = append(*cache, cachedFreeCandidate{
			cand: domain.EventCandidate{
				ID:              *saved.EventID,
				Title:           saved.EventTitle,
				Summary:         mat.Body,
				EmbeddingModel:  matModel,
				EmbeddingVector: matVec,
				LastActivityAt:  saved.OccurredAt,
			},
			count: 1,
		})
	}
	return true, nil
}

// findBestFreeEventCandidate selects the best matching candidate 事件 within the 14-day window.
// Vector similarity matches (cosine >= 0.78) are strictly prioritized over lexical overlap fallback
// matches (Dice >= 0.35) so raw scores from different scales never compete directly.
func findBestFreeEventCandidate(
	mat domain.Material,
	matVec []float32,
	matModel string,
	recent []cachedFreeCandidate,
) (int, domain.EventCandidate, bool) {
	useVector := len(matVec) > 0 && matModel != ""
	var (
		bestVecIdx = -1
		bestVec    domain.EventCandidate
		bestLexIdx = -1
		bestLex    domain.EventCandidate
	)
	for i, entry := range recent {
		cand := entry.cand
		if useVector && cand.EmbeddingModel == matModel && len(cand.EmbeddingVector) == len(matVec) {
			sim := vector.CosineSimilarity(matVec, cand.EmbeddingVector)
			if sim >= heatAutoGroupVectorThreshold {
				if bestVecIdx < 0 || sim > bestVec.Similarity || (sim == bestVec.Similarity && cand.LastActivityAt.After(bestVec.LastActivityAt)) {
					cand.Similarity = sim
					cand.RecallMode = domain.RecallModeVector
					bestVec = cand
					bestVecIdx = i
				}
			}
			continue
		}
		lex := vector.LexicalSimilarity(mat.Title, mat.Body, cand.Title, cand.Summary)
		if lex >= heatAutoGroupLexicalThreshold {
			if bestLexIdx < 0 || lex > bestLex.Similarity || (lex == bestLex.Similarity && cand.LastActivityAt.After(bestLex.LastActivityAt)) {
				cand.Similarity = lex
				cand.RecallMode = domain.RecallModeLexical
				bestLex = cand
				bestLexIdx = i
			}
		}
	}
	if bestVecIdx >= 0 {
		return bestVecIdx, bestVec, true
	}
	if bestLexIdx >= 0 {
		return bestLexIdx, bestLex, true
	}
	return -1, domain.EventCandidate{}, false
}

// processHeatDrivenEvents evaluates all 热度驱动 candidate 事件 that reached the 48-hour independent
// 信源 threshold (or resumes previously qualified events):
// 1. Reviews unreviewed event members with the paid event_group model and re-verifies threshold.
// 2. Marks confirmed events as "达标热门事件" and picks the best 代表资料 (higher tier, fuller body).
// 3. Runs dual independent blind scoring and Chinese writing under the 热度驱动 关注领域's rules.
// 4. Triggers one cross-domain 预筛 against eligible 逐条评分 关注领域 after representative writing completes.
func (p *Processor) processHeatDrivenEvents(ctx context.Context, summary *domain.PipelineRunSummary) (stepOutcome, error) {
	now := p.clk.Now()
	candidates, err := p.store.ListHeatDrivenCandidates(ctx, now)
	if err != nil {
		return outcomeContinue, err
	}

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return outcomeContinue, ctx.Err()
		}
		outcome, err := p.processSingleHeatCandidate(ctx, cand, now, summary)
		if outcome != outcomeContinue {
			return outcome, nil
		}
		if err != nil {
			log.Printf("pipeline heat_driven candidate (event=%d, interest=%d) error: %v", cand.EventID, cand.Interest.ID, err)
		}
	}
	return outcomeContinue, nil
}

func (p *Processor) processSingleHeatCandidate(
	ctx context.Context,
	cand store.HeatQualificationCandidate,
	now time.Time,
	summary *domain.PipelineRunSummary,
) (stepOutcome, error) {
	qual := cand.Qualification
	if qual == nil {
		createdQual, outcome, err := p.verifyAndQualifyHeatEvent(ctx, cand.EventID, cand.Interest, now, summary)
		if outcome != outcomeContinue || err != nil || createdQual == nil {
			return outcome, err
		}
		qual = createdQual
	}

	repMat, err := p.store.GetMaterial(ctx, qual.RepresentativeMaterialID)
	if err != nil {
		return outcomeContinue, err
	}

	if repMat.IsExpiredAt(p.clk.Now()) {
		summary.ExpiredSkipped++
		return outcomeContinue, nil
	}

	sel, err := p.store.GetSelection(ctx, repMat.ID, cand.Interest.ID)
	if errors.Is(err, store.ErrNotFound) {
		if _, markErr := p.store.MarkHeatEventQualified(ctx, cand.EventID, cand.Interest.ID, repMat.ID, qual.UniqueSourceCount, now); markErr != nil {
			return outcomeContinue, markErr
		}
		sel, err = p.store.GetSelection(ctx, repMat.ID, cand.Interest.ID)
	}
	if err != nil {
		return outcomeContinue, err
	}

	if !sel.ManualLocked && (sel.Status == domain.SelectionStatusPending || sel.Status == domain.SelectionStatusScored) {
		deduped, checkErr := p.dedupSelectionIfEventAlreadySelected(
			ctx, cand.EventID, repMat.ID, cand.Interest.ID,
			"同一事件在本关注领域已有精选", summary,
		)
		if checkErr != nil {
			return outcomeContinue, checkErr
		}
		if !deduped {
			if outcome := p.processSelection(ctx, repMat, cand.Interest, sel, nil, summary); outcome != outcomeContinue {
				return outcome, nil
			}
		}
		sel, err = p.store.GetSelection(ctx, repMat.ID, cand.Interest.ID)
		if err != nil {
			return outcomeContinue, err
		}
	}

	// Step 4: After the 热度驱动 代表资料 is promoted and written, run one cross-domain 预筛
	// against eligible 逐条评分 关注领域 (ADR-0005).
	if sel.Status == domain.SelectionStatusSelected && !qual.CrossDomainChecked {
		if outcome, err := p.runCrossDomainDiscovery(ctx, cand.EventID, cand.Interest.ID, repMat, sel, summary); outcome != outcomeContinue || err != nil {
			return outcome, err
		}
	}

	return outcomeContinue, nil
}

func (p *Processor) runCrossDomainDiscovery(
	ctx context.Context,
	eventID, heatInterestID int64,
	repMat domain.Material,
	heatSel domain.MaterialSelection,
	summary *domain.PipelineRunSummary,
) (stepOutcome, error) {
	targets, err := p.store.ListCrossDomainTargetInterests(ctx, eventID, repMat.ID)
	if err != nil {
		return outcomeContinue, err
	}
	if len(targets) == 0 {
		if err := p.store.MarkHeatCrossDomainChecked(ctx, eventID, heatInterestID, p.clk.Now()); err != nil {
			return outcomeContinue, err
		}
		return outcomeContinue, nil
	}

	// Enrich prescreen context with the written Chinese title/summary while preserving the original material content.
	prescreenMat := repMat
	var enriched strings.Builder
	if strings.TrimSpace(heatSel.ZhTitle) != "" {
		enriched.WriteString("中文标题：")
		enriched.WriteString(strings.TrimSpace(heatSel.ZhTitle))
		enriched.WriteString("\n")
	}
	if strings.TrimSpace(heatSel.ZhSummary) != "" {
		enriched.WriteString("中文摘要：")
		enriched.WriteString(strings.TrimSpace(heatSel.ZhSummary))
		enriched.WriteString("\n\n")
	}
	enriched.WriteString(repMat.Body)
	prescreenMat.Body = enriched.String()

	decisions, err := p.gateway.Prescreen(ctx, prescreenMat, targets)
	if err != nil {
		if errors.Is(err, llm.ErrBudgetTripped) {
			return outcomeBudgetTripped, nil
		}
		if errors.Is(err, llm.ErrModelNotConfigured) {
			// Unconfigured prescreen should defer cross-domain checks without starving other 热度驱动 events.
			return outcomeContinue, nil
		}
		if errors.Is(err, llm.ErrInvalidModelOutput) {
			fallback := buildUnknownPrescreenRecords(repMat.ID, targets, "跨界预筛输出校验失败")
			if saveErr := p.store.SaveCrossDomainCheckResults(ctx, eventID, heatInterestID, repMat.ID, fallback, p.clk.Now()); saveErr != nil {
				return outcomeContinue, saveErr
			}
			log.Printf("cross-domain prescreen for event %d material %d invalid output, recorded UNKNOWN: %v", eventID, repMat.ID, err)
			return outcomeContinue, nil
		}
		return outcomeContinue, err
	}

	recs := prescreenDecisionsToRecords(repMat.ID, decisions)
	targetByID := make(map[int64]domain.Interest, len(targets))
	for _, it := range targets {
		targetByID[it.ID] = it
	}
	passedTargets := make([]domain.Interest, 0, len(decisions))
	for _, d := range decisions {
		if d.Verdict == domain.PrescreenPass {
			if it, ok := targetByID[d.InterestID]; ok {
				passedTargets = append(passedTargets, it)
			}
		}
	}

	if err := p.store.SaveCrossDomainCheckResults(ctx, eventID, heatInterestID, repMat.ID, recs, p.clk.Now()); err != nil {
		return outcomeContinue, err
	}
	summary.Prescreened++
	summary.CrossDomainPrescreened++

	for _, target := range passedTargets {
		sel, selErr := p.store.GetSelection(ctx, repMat.ID, target.ID)
		if selErr != nil {
			log.Printf("load cross-domain selection (%d,%d): %v", repMat.ID, target.ID, selErr)
			continue
		}
		if outcome := p.processCrossDomainSelection(ctx, eventID, repMat, target, sel, summary); outcome != outcomeContinue {
			return outcome, nil
		}
	}
	return outcomeContinue, nil
}

func (p *Processor) processCrossDomainSelection(
	ctx context.Context,
	eventID int64,
	repMat domain.Material,
	target domain.Interest,
	sel domain.MaterialSelection,
	summary *domain.PipelineRunSummary,
) stepOutcome {
	if sel.ManualLocked {
		return outcomeContinue
	}
	if sel.Status == domain.SelectionStatusPending || sel.Status == domain.SelectionStatusScored {
		deduped, err := p.dedupSelectionIfEventAlreadySelected(
			ctx, eventID, repMat.ID, target.ID,
			"同一事件在该逐条评分关注领域已有精选", summary,
		)
		if err != nil {
			log.Printf("cross-domain check/mark event dedup (%d,%d): %v", eventID, target.ID, err)
			return outcomeContinue
		}
		if deduped {
			return outcomeContinue
		}
	}
	return p.processSelection(ctx, repMat, target, sel, nil, summary)
}

// processPendingCrossDomainSelections resumes any pending/scored cross-domain 逐条评分 selections
// that were interrupted mid-scoring/writing by 预算熔断 or transient upstream failures.
func (p *Processor) processPendingCrossDomainSelections(ctx context.Context, summary *domain.PipelineRunSummary) (stepOutcome, error) {
	var afterID int64
	for {
		batch, err := p.store.ListPendingCrossDomainSelections(ctx, afterID, pendingBatchSize)
		if err != nil {
			return outcomeContinue, err
		}
		if len(batch) == 0 {
			return outcomeContinue, nil
		}
		for _, item := range batch {
			if ctx.Err() != nil {
				return outcomeContinue, ctx.Err()
			}
			afterID = item.Selection.ID
			if outcome := p.processCrossDomainSelection(ctx, item.EventID, item.Material, item.Interest, item.Selection, summary); outcome != outcomeContinue {
				return outcome, nil
			}
		}
		if len(batch) < pendingBatchSize {
			return outcomeContinue, nil
		}
	}
}

func (p *Processor) verifyAndQualifyHeatEvent(
	ctx context.Context,
	eventID int64,
	it domain.Interest,
	now time.Time,
	summary *domain.PipelineRunSummary,
) (*store.HeatQualification, stepOutcome, error) {
	minSources := it.HeatMinSources
	if minSources <= 0 {
		minSources = domain.DefaultHeatMinSources
	}

	members, err := p.store.ListHeatEventMembers48h(ctx, eventID, it.ID, now)
	if err != nil {
		return nil, outcomeContinue, err
	}
	uniqueCount := countUniqueSources(members)
	if uniqueCount < minSources {
		return nil, outcomeContinue, nil
	}

	// Step 1: If any 48h member mounted to this 热度驱动 关注领域 has not yet been reviewed and
	// event_group model is configured, review member cohesion to filter false merges and roundups.
	if hasUnreviewedMembers(members) {
		groupCfg, cfgErr := p.store.GetModelConfig(ctx, domain.ModelStepEventGroup)
		if cfgErr != nil {
			return nil, outcomeContinue, cfgErr
		}
		if groupCfg.Ready() {
			evTitle, evSummary, infoErr := p.store.GetEventBasicInfo(ctx, eventID)
			if infoErr != nil {
				return nil, outcomeContinue, infoErr
			}
			// Never let a private 热度驱动 interest overwrite global event text that guests might view.
			allowTextUpdate := it.Visibility == domain.VisibilityPublic
			anchorRep, _ := pickRepresentativeMember(members)
			reviewSlice := selectMembersForReviewPrompt(members, maxMemberReviewPromptCount)
			promptEntries := make([]llm.EventMemberPromptEntry, 0, len(reviewSlice))
			for _, m := range reviewSlice {
				promptEntries = append(promptEntries, llm.EventMemberPromptEntry{
					MaterialID: m.MaterialID,
					Title:      m.Title,
					Body:       m.BodyExcerpt,
				})
			}

			dec, revErr := p.gateway.ReviewHeatEventMembers(ctx, anchorRep.MaterialID, it.ID, evTitle, evSummary, promptEntries)
			if revErr != nil {
				if errors.Is(revErr, llm.ErrBudgetTripped) {
					return nil, outcomeBudgetTripped, nil
				}
				if errors.Is(revErr, llm.ErrModelNotConfigured) {
					return nil, outcomeContinue, nil
				}
				if errors.Is(revErr, llm.ErrInvalidModelOutput) {
					keepAll := make([]int64, 0, len(members))
					for _, m := range members {
						keepAll = append(keepAll, m.MaterialID)
					}
					p.freeGroupMu.Lock()
					applyErr := p.store.ApplyHeatEventMemberReview(ctx, eventID, keepAll, nil, nil, "", "", "成员复核输出校验失败，维持原归组", false, p.clk.Now())
					p.freeGroupMu.Unlock()
					if applyErr != nil {
						return nil, outcomeContinue, applyErr
					}
					log.Printf("heat event %d member review invalid output, keeping existing members: %v", eventID, revErr)
				} else {
					return nil, outcomeContinue, revErr
				}
			} else {
				p.freeGroupMu.Lock()
				applyErr := p.store.ApplyHeatEventMemberReview(
					ctx, eventID,
					dec.KeepMaterialIDs, dec.RemoveMaterialIDs, dec.RoundupMaterialIDs,
					dec.EventTitle, dec.EventSummary, dec.Reason, allowTextUpdate, p.clk.Now(),
				)
				p.freeGroupMu.Unlock()
				if applyErr != nil {
					return nil, outcomeContinue, applyErr
				}
			}

			// Re-load 48h members and re-verify independent source count after filtering false merges.
			members, err = p.store.ListHeatEventMembers48h(ctx, eventID, it.ID, now)
			if err != nil {
				return nil, outcomeContinue, err
			}
			uniqueCount = countUniqueSources(members)
			if uniqueCount < minSources {
				return nil, outcomeContinue, nil
			}
		}
	}

	// Step 2: Pick 代表资料 (higher 信源等级 first, then more complete body).
	repMember, ok := pickRepresentativeMember(members)
	if !ok {
		return nil, outcomeContinue, nil
	}

	// Step 3: Mark as "达标热门事件" and persist heat qualification + pending selection.
	qual, err := p.store.MarkHeatEventQualified(ctx, eventID, it.ID, repMember.MaterialID, uniqueCount, p.clk.Now())
	if err != nil {
		return nil, outcomeContinue, err
	}
	summary.HeatQualifiedEvents++
	return &qual, outcomeContinue, nil
}

func selectMembersForReviewPrompt(members []store.HeatEventMember, maxCount int) []store.HeatEventMember {
	if maxCount <= 0 || len(members) <= maxCount {
		return members
	}
	// Prioritize unreviewed members and the representative anchor while keeping prompt bounded (ADR-0003).
	out := make([]store.HeatEventMember, 0, maxCount)
	seen := make(map[int64]struct{}, maxCount)
	if rep, ok := pickRepresentativeMember(members); ok {
		out = append(out, rep)
		seen[rep.MaterialID] = struct{}{}
	}
	for _, m := range members {
		if len(out) >= maxCount {
			break
		}
		if !m.Reviewed {
			if _, ok := seen[m.MaterialID]; !ok {
				out = append(out, m)
				seen[m.MaterialID] = struct{}{}
			}
		}
	}
	for _, m := range members {
		if len(out) >= maxCount {
			break
		}
		if _, ok := seen[m.MaterialID]; !ok {
			out = append(out, m)
			seen[m.MaterialID] = struct{}{}
		}
	}
	return out
}

func countUniqueSources(members []store.HeatEventMember) int {
	seen := make(map[int64]struct{}, len(members))
	for _, m := range members {
		seen[m.SourceID] = struct{}{}
	}
	return len(seen)
}

func hasUnreviewedMembers(members []store.HeatEventMember) bool {
	for _, m := range members {
		if !m.Reviewed && !m.ManualLocked {
			return true
		}
	}
	return false
}

// pickRepresentativeMember chooses the single 代表资料 from 48h event members mounted to the
// 热度驱动 关注领域: higher 信源等级 (tier 1 > tier 2 > tier 3) first, then more complete body.
func pickRepresentativeMember(members []store.HeatEventMember) (store.HeatEventMember, bool) {
	if len(members) == 0 {
		return store.HeatEventMember{}, false
	}
	best := members[0]
	for _, m := range members[1:] {
		if isBetterRepresentative(m, best) {
			best = m
		}
	}
	return best, true
}

func isBetterRepresentative(a, b store.HeatEventMember) bool {
	if a.SourceTier != b.SourceTier {
		return a.SourceTier < b.SourceTier // Tier 1 < Tier 2 < Tier 3
	}
	if a.BodyRuneLen != b.BodyRuneLen {
		return a.BodyRuneLen > b.BodyRuneLen
	}
	if !a.OccurredAt.Equal(b.OccurredAt) {
		return a.OccurredAt.After(b.OccurredAt)
	}
	return a.MaterialID < b.MaterialID
}
