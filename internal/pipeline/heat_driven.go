package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/llm"
	"github.com/huiyeo/yao-hot/internal/store"
	"github.com/huiyeo/yao-hot/internal/vector"
)

const (
	// Thresholds for zero-cost automatic event grouping in 热度驱动 关注领域 (ADR-0005).
	heatAutoGroupVectorThreshold  = 0.78
	heatAutoGroupLexicalThreshold = 0.35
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
// 2. For 资料 mounted exclusively to 热度驱动 关注领域, immediately group into a recent 14-day
//    global 事件 via vector similarity (or lexical overlap fallback) with zero paid model calls.
func (p *Processor) OnMaterialPersisted(ctx context.Context, mat domain.Material) {
	if mat.ID <= 0 {
		return
	}
	heatOnly, err := p.store.IsHeatDrivenOnlySource(ctx, mat.SourceID)
	if err != nil {
		log.Printf("check heat_driven source for material %d: %v", mat.ID, err)
		p.EmbedMaterial(ctx, mat)
		return
	}
	if !heatOnly {
		p.EmbedMaterial(ctx, mat)
		return
	}
	if _, err := p.ensureEmbeddedAndGroupHeatDrivenFree(ctx, mat); err != nil {
		log.Printf("free heat_driven grouping for material %d failed: %v", mat.ID, err)
	}
}

// groupPendingHeatDrivenMaterialsFree sweeps any ungrouped 热度驱动 资料 in bounded batches using
// ONLY free vector similarity / lexical overlap. It intentionally runs even during 预算熔断.
func (p *Processor) groupPendingHeatDrivenMaterialsFree(ctx context.Context, summary *domain.PipelineRunSummary) error {
	var afterID int64
	for {
		batch, err := p.store.ListUngroupedHeatDrivenMaterials(ctx, afterID, pendingBatchSize)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, mat := range batch {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			afterID = mat.ID
			grouped, err := p.ensureEmbeddedAndGroupHeatDrivenFree(ctx, mat)
			if err != nil {
				log.Printf("free heat_driven grouping for material %d failed: %v", mat.ID, err)
				continue
			}
			if grouped {
				summary.HeatGrouped++
				summary.GroupedEvents++
			}
		}
		if len(batch) < pendingBatchSize {
			return nil
		}
	}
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

	matVec, matModel, err := p.store.GetMaterialEmbedding(ctx, mat.ID)
	if err != nil {
		return false, err
	}
	if len(matVec) == 0 {
		p.EmbedMaterial(ctx, mat)
		matVec, matModel, err = p.store.GetMaterialEmbedding(ctx, mat.ID)
		if err != nil {
			return false, err
		}
	}

	p.freeGroupMu.Lock()
	defer p.freeGroupMu.Unlock()

	if existing, err := p.store.GetMaterialEventGrouping(ctx, mat.ID); err != nil {
		return false, err
	} else if existing != nil {
		return false, nil
	}

	now := p.clk.Now()
	cutoff := now.Add(-time.Duration(domain.EventRecallWindowDays) * 24 * time.Hour)
	recent, err := p.store.ListRecentEventCandidates(ctx, cutoff)
	if err != nil {
		return false, err
	}

	best, matched := findBestFreeEventCandidate(mat, matVec, matModel, recent)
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
		return err == nil, err
	}

	recallMode := domain.RecallModeNone
	if len(recent) > 0 {
		if len(matVec) > 0 && matModel != "" {
			recallMode = domain.RecallModeVector
		} else {
			recallMode = domain.RecallModeLexical
		}
	}
	_, err = p.store.CreateEventWithMaterial(ctx, store.EventGroupingWrite{
		Material:        mat,
		Title:           mat.Title,
		EmbeddingModel:  matModel,
		EmbeddingVector: matVec,
		RecallMode:      recallMode,
		Reviewed:        false,
		Reason:          "热度驱动免付费初建事件",
		Now:             now,
	})
	return err == nil, err
}

func findBestFreeEventCandidate(
	mat domain.Material,
	matVec []float32,
	matModel string,
	recent []domain.EventCandidate,
) (domain.EventCandidate, bool) {
	useVector := len(matVec) > 0 && matModel != ""
	var (
		best    domain.EventCandidate
		matched bool
	)
	for _, cand := range recent {
		var sim float64
		var mode domain.RecallMode
		var ok bool

		if useVector && cand.EmbeddingModel == matModel && len(cand.EmbeddingVector) == len(matVec) {
			sim = vector.CosineSimilarity(matVec, cand.EmbeddingVector)
			mode = domain.RecallModeVector
			ok = sim >= heatAutoGroupVectorThreshold
		} else {
			sim = vector.LexicalSimilarity(mat.Title, mat.Body, cand.Title, cand.Summary)
			mode = domain.RecallModeLexical
			ok = sim >= heatAutoGroupLexicalThreshold
		}
		if !ok {
			continue
		}
		if !matched || sim > best.Similarity || (sim == best.Similarity && cand.LastActivityAt.After(best.LastActivityAt)) {
			cand.Similarity = sim
			cand.RecallMode = mode
			best = cand
			matched = true
		}
	}
	return best, matched
}

// processHeatDrivenEvents evaluates all 热度驱动 candidate 事件 that reached the 48-hour independent
// 信源 threshold (or resumes previously qualified events):
// 1. Reviews unreviewed event members with the paid event_group model and re-verifies threshold.
// 2. Marks confirmed events as "达标热门事件" and picks the best 代表资料 (higher tier, fuller body).
// 3. Runs dual independent blind scoring and Chinese writing under the 热度驱动 关注领域's rules.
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

	sel, err := p.store.GetSelection(ctx, repMat.ID, cand.Interest.ID)
	if errors.Is(err, store.ErrNotFound) {
		// Ensure selection row exists in case of partial recovery.
		if _, markErr := p.store.MarkHeatEventQualified(ctx, cand.EventID, cand.Interest.ID, repMat.ID, qual.UniqueSourceCount, now); markErr != nil {
			return outcomeContinue, markErr
		}
		sel, err = p.store.GetSelection(ctx, repMat.ID, cand.Interest.ID)
	}
	if err != nil {
		return outcomeContinue, err
	}

	if sel.Status == domain.SelectionStatusPending || sel.Status == domain.SelectionStatusScored {
		// Avoid duplicate selection if this event already has a 精选 in the same 热度驱动 关注领域.
		alreadySelected, checkErr := p.store.HasSelectedMaterialInEvent(ctx, cand.EventID, cand.Interest.ID)
		if checkErr != nil {
			return outcomeContinue, checkErr
		}
		if alreadySelected {
			if err := p.store.MarkSelectionDeduped(ctx, repMat.ID, cand.Interest.ID, "同一事件在本关注领域已有精选", p.clk.Now()); err != nil {
				return outcomeContinue, err
			}
			summary.Deduped++
		} else {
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
		if outcome, handled := classifyBatchStopError(err); handled {
			return outcome, nil
		}
		if errors.Is(err, llm.ErrInvalidModelOutput) {
			fallback := make([]domain.PrescreenRecord, 0, len(targets))
			for _, it := range targets {
				fallback = append(fallback, domain.PrescreenRecord{
					MaterialID: repMat.ID,
					InterestID: it.ID,
					Verdict:    domain.PrescreenUnknown,
					Reason:     "跨界预筛输出校验失败",
				})
			}
			if saveErr := p.store.SaveCrossDomainCheckResults(ctx, eventID, heatInterestID, repMat.ID, fallback, p.clk.Now()); saveErr != nil {
				return outcomeContinue, saveErr
			}
			log.Printf("cross-domain prescreen for event %d material %d invalid output, recorded UNKNOWN: %v", eventID, repMat.ID, err)
			return outcomeContinue, nil
		}
		return outcomeContinue, err
	}

	recs := make([]domain.PrescreenRecord, 0, len(decisions))
	passedTargets := make([]domain.Interest, 0, len(decisions))
	targetByID := make(map[int64]domain.Interest, len(targets))
	for _, it := range targets {
		targetByID[it.ID] = it
	}
	for _, d := range decisions {
		recs = append(recs, domain.PrescreenRecord{
			MaterialID: repMat.ID,
			InterestID: d.InterestID,
			Verdict:    d.Verdict,
			Reason:     d.Reason,
		})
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
	if eventID > 0 && (sel.Status == domain.SelectionStatusPending || sel.Status == domain.SelectionStatusScored) {
		alreadySelected, err := p.store.HasSelectedMaterialInEvent(ctx, eventID, target.ID)
		if err != nil {
			log.Printf("cross-domain check event dedup (%d,%d): %v", eventID, target.ID, err)
			return outcomeContinue
		}
		if alreadySelected {
			if err := p.store.MarkSelectionDeduped(ctx, repMat.ID, target.ID, "同一事件在该逐条评分关注领域已有精选", p.clk.Now()); err != nil {
				log.Printf("cross-domain mark deduped (%d,%d): %v", repMat.ID, target.ID, err)
			} else {
				summary.Deduped++
			}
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
	uniqueCount := countUniqueSourcesInInterest(members)
	if uniqueCount < minSources {
		return nil, outcomeContinue, nil
	}

	// Step 1: If any 48h member has not yet been reviewed and event_group model is configured,
	// review event membership to filter out vector/lexical false merges and roundups.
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
			anchorRep, _ := pickRepresentativeMaterial(members)
			promptItems := make([]llm.EventMemberPromptItem, 0, len(members))
			for _, m := range members {
				promptItems = append(promptItems, llm.EventMemberPromptItem{
					MaterialID: m.Material.ID,
					Title:      m.Material.Title,
					Body:       m.Material.Body,
				})
			}

			dec, revErr := p.gateway.ReviewHeatEventMembers(ctx, anchorRep.ID, it.ID, evTitle, evSummary, promptItems)
			if revErr != nil {
				if outcome, handled := classifyBatchStopError(revErr); handled {
					return nil, outcome, nil
				}
				if errors.Is(revErr, llm.ErrInvalidModelOutput) {
					// Avoid infinite re-billing on malformed review output by marking current members reviewed.
					keepAll := make([]int64, 0, len(members))
					for _, m := range members {
						keepAll = append(keepAll, m.Material.ID)
					}
					if applyErr := p.store.ApplyHeatEventMemberReview(ctx, eventID, keepAll, nil, nil, "", "", "成员复核输出校验失败，维持原归组", p.clk.Now()); applyErr != nil {
						return nil, outcomeContinue, applyErr
					}
					log.Printf("heat event %d member review invalid output, keeping existing members: %v", eventID, revErr)
				} else {
					return nil, outcomeContinue, revErr
				}
			} else {
				if applyErr := p.store.ApplyHeatEventMemberReview(
					ctx, eventID,
					dec.KeepMaterialIDs, dec.RemoveMaterialIDs, dec.RoundupMaterialIDs,
					dec.EventTitle, dec.EventSummary, dec.Reason, p.clk.Now(),
				); applyErr != nil {
					return nil, outcomeContinue, applyErr
				}
			}

			// Re-load 48h members and re-verify independent source count after filtering false merges!
			members, err = p.store.ListHeatEventMembers48h(ctx, eventID, it.ID, now)
			if err != nil {
				return nil, outcomeContinue, err
			}
			uniqueCount = countUniqueSourcesInInterest(members)
			if uniqueCount < minSources {
				return nil, outcomeContinue, nil
			}
		}
	}

	// Step 2: Pick 代表资料 (higher 信源等级 first, then more complete body).
	repMat, ok := pickRepresentativeMaterial(members)
	if !ok {
		return nil, outcomeContinue, nil
	}

	// Step 3: Mark as "达标热门事件" and persist heat qualification + pending selection.
	qual, err := p.store.MarkHeatEventQualified(ctx, eventID, it.ID, repMat.ID, uniqueCount, p.clk.Now())
	if err != nil {
		return nil, outcomeContinue, err
	}
	summary.HeatQualifiedEvents++
	return &qual, outcomeContinue, nil
}

func countUniqueSourcesInInterest(members []store.HeatEventMember) int {
	seen := make(map[int64]struct{}, len(members))
	for _, m := range members {
		if m.InInterest {
			seen[m.Material.SourceID] = struct{}{}
		}
	}
	return len(seen)
}

func hasUnreviewedMembers(members []store.HeatEventMember) bool {
	for _, m := range members {
		if !m.Reviewed {
			return true
		}
	}
	return false
}

// pickRepresentativeMaterial chooses the single 代表资料 from 48h event members mounted to the
// 热度驱动 关注领域: higher 信源等级 (tier 1 > tier 2 > tier 3) first, then more complete body.
func pickRepresentativeMaterial(members []store.HeatEventMember) (domain.Material, bool) {
	var (
		best    store.HeatEventMember
		bestLen int
		found   bool
	)
	for _, m := range members {
		if !m.InInterest {
			continue
		}
		bodyLen := utf8.RuneCountInString(strings.TrimSpace(m.Material.Body))
		if !found || isBetterRepresentative(m, bodyLen, best, bestLen) {
			best = m
			bestLen = bodyLen
			found = true
		}
	}
	if !found {
		return domain.Material{}, false
	}
	return best.Material, true
}

func isBetterRepresentative(a store.HeatEventMember, aBodyLen int, b store.HeatEventMember, bBodyLen int) bool {
	if a.Material.SourceTier != b.Material.SourceTier {
		return a.Material.SourceTier < b.Material.SourceTier // Tier 1 < Tier 2 < Tier 3
	}
	if aBodyLen != bBodyLen {
		return aBodyLen > bBodyLen
	}
	if !a.OccurredAt.Equal(b.OccurredAt) {
		return a.OccurredAt.After(b.OccurredAt)
	}
	return a.Material.ID < b.Material.ID
}
