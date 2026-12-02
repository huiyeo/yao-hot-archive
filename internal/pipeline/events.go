package pipeline

import (
	"context"
	"errors"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/huiyeo/yao-hot/internal/domain"
	"github.com/huiyeo/yao-hot/internal/llm"
	"github.com/huiyeo/yao-hot/internal/store"
	"github.com/huiyeo/yao-hot/internal/vector"
)

const (
	maxRecalledCandidates = 8
	minVectorSimilarity   = 0.30
	minLexicalSimilarity  = 0.15
	embeddingBatchSize    = 100
)

func buildEmbeddingInput(title, body string) string {
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if body == "" {
		return title
	}
	runes := []rune(body)
	if len(runes) > 1000 {
		body = string(runes[:1000])
	}
	if title == "" {
		return body
	}
	return title + "\n" + body
}

// EmbedMaterial computes and persists the free embedding vector for one newly ingested 资料.
// If the embedding model is unconfigured or the remote endpoint fails, it degrades gracefully
// without blocking ingestion (event recall automatically falls back to lexical overlap).
func (p *Processor) EmbedMaterial(ctx context.Context, mat domain.Material) {
	if mat.ID <= 0 {
		return
	}
	text := buildEmbeddingInput(mat.Title, mat.Body)
	if text == "" {
		return
	}
	vec, model, err := p.gateway.Embed(ctx, text)
	if err != nil {
		if !errors.Is(err, llm.ErrModelNotConfigured) {
			log.Printf("embed material %d degraded to lexical fallback: %v", mat.ID, err)
		}
		return
	}
	if err := p.store.SaveMaterialEmbedding(ctx, mat.ID, model, vec, p.clk.Now()); err != nil {
		log.Printf("save embedding for material %d failed: %v", mat.ID, err)
	}
}

// RecomputeRecentEmbeddings recomputes embeddings for all 资料 collected in the last 14 days
// in bounded cursor batches (ADR-0003) using the currently configured embedding model,
// and refreshes recent event centroid vectors.
func (p *Processor) RecomputeRecentEmbeddings(ctx context.Context) (domain.EmbeddingRecomputeSummary, error) {
	cfg, err := p.store.GetModelConfig(ctx, domain.ModelStepEmbedding)
	if err != nil {
		return domain.EmbeddingRecomputeSummary{}, err
	}
	if !cfg.Ready() {
		return domain.EmbeddingRecomputeSummary{}, llm.ErrModelNotConfigured
	}

	now := p.clk.Now()
	cutoff := now.Add(-time.Duration(domain.EventRecallWindowDays) * 24 * time.Hour)
	summary := domain.EmbeddingRecomputeSummary{Model: cfg.Model}

	var afterID int64
	for {
		batch, err := p.store.ListMaterialsSinceBatch(ctx, cutoff, afterID, embeddingBatchSize)
		if err != nil {
			return summary, err
		}
		if len(batch) == 0 {
			break
		}
		for _, mat := range batch {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			afterID = mat.ID
			summary.Scanned++

			text := buildEmbeddingInput(mat.Title, mat.BodyExcerpt)
			if text == "" {
				continue
			}
			vec, model, embErr := p.gateway.Embed(ctx, text)
			if embErr != nil {
				summary.Failed++
				log.Printf("recompute embedding for material %d failed: %v", mat.ID, embErr)
				continue
			}
			if saveErr := p.store.SaveMaterialEmbedding(ctx, mat.ID, model, vec, p.clk.Now()); saveErr != nil {
				summary.Failed++
				log.Printf("save recomputed embedding for material %d failed: %v", mat.ID, saveErr)
				continue
			}
			summary.Updated++
		}
		if len(batch) < embeddingBatchSize {
			break
		}
	}

	if summary.Updated > 0 {
		refreshed, err := p.store.RefreshEventCentroidsSince(ctx, cutoff, cfg.Model, p.clk.Now())
		if err != nil {
			log.Printf("refresh event centroids failed: %v", err)
		} else {
			summary.EventsRefreshed = refreshed
		}
	}
	return summary, nil
}

// recallCandidates scans ONLY global 事件 from the last 14 days (ADR-0004), using cosine similarity
// when embeddings are available and automatically degrading to title/summary lexical overlap otherwise.
func (p *Processor) recallCandidates(
	ctx context.Context,
	mat domain.Material,
	matVec []float32,
	matModel string,
	now time.Time,
) ([]domain.EventCandidate, domain.RecallMode, error) {
	cutoff := now.Add(-time.Duration(domain.EventRecallWindowDays) * 24 * time.Hour)
	recent, err := p.store.ListRecentEventCandidates(ctx, cutoff)
	if err != nil {
		return nil, domain.RecallModeNone, err
	}
	if len(recent) == 0 {
		return nil, domain.RecallModeNone, nil
	}

	useVector := len(matVec) > 0 && matModel != ""
	overallMode := domain.RecallModeLexical
	if useVector {
		overallMode = domain.RecallModeVector
	}

	scored := make([]domain.EventCandidate, 0, len(recent))
	sawVectorMatch := false
	for _, cand := range recent {
		if useVector && cand.EmbeddingModel == matModel && len(cand.EmbeddingVector) == len(matVec) {
			sim := vector.CosineSimilarity(matVec, cand.EmbeddingVector)
			if sim >= minVectorSimilarity {
				cand.Similarity = sim
				cand.RecallMode = domain.RecallModeVector
				scored = append(scored, cand)
				sawVectorMatch = true
			}
			continue
		}
		// Automatic fallback to title/summary lexical overlap when vectors are missing or model-mismatched.
		lex := vector.LexicalSimilarity(mat.Title, mat.Body, cand.Title, cand.Summary)
		if lex >= minLexicalSimilarity {
			cand.Similarity = lex
			cand.RecallMode = domain.RecallModeLexical
			scored = append(scored, cand)
		}
	}

	if useVector && !sawVectorMatch && len(scored) > 0 {
		overallMode = domain.RecallModeLexical
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].Similarity != scored[j].Similarity {
			return scored[i].Similarity > scored[j].Similarity
		}
		return scored[i].LastActivityAt.After(scored[j].LastActivityAt)
	})
	if len(scored) > maxRecalledCandidates {
		scored = scored[:maxRecalledCandidates]
	}
	return scored, overallMode, nil
}

// groupMaterialEvent executes 14-day candidate recall, event_group classification,
// optional event_review verification, and persists the global 事件 assignment.
// Returns (nil, outcomeContinue, nil) gracefully when event_group model is not configured.
func (p *Processor) groupMaterialEvent(
	ctx context.Context,
	mat domain.Material,
	summary *domain.PipelineRunSummary,
) (*domain.MaterialEventGrouping, stepOutcome, error) {
	if existing, err := p.store.GetMaterialEventGrouping(ctx, mat.ID); err != nil {
		return nil, outcomeContinue, err
	} else if existing != nil {
		return existing, outcomeContinue, nil
	}

	groupCfg, err := p.store.GetModelConfig(ctx, domain.ModelStepEventGroup)
	if err != nil {
		return nil, outcomeContinue, err
	}
	if !groupCfg.Ready() {
		return nil, outcomeContinue, nil
	}

	matVec, matModel, err := p.store.GetMaterialEmbedding(ctx, mat.ID)
	if err != nil {
		return nil, outcomeContinue, err
	}

	now := p.clk.Now()
	candidates, recallMode, err := p.recallCandidates(ctx, mat, matVec, matModel, now)
	if err != nil {
		return nil, outcomeContinue, err
	}

	decision, err := p.gateway.GroupEvent(ctx, mat, candidates)
	if err != nil {
		if outcome, handled := classifyBatchStopError(err); handled {
			return nil, outcome, nil
		}
		if errors.Is(err, llm.ErrInvalidModelOutput) {
			// Avoid infinite re-billing on malformed output by creating a standalone event safely.
			log.Printf("pipeline material %d event_group output invalid, creating standalone event: %v", mat.ID, err)
			saved, createErr := p.store.CreateEventWithMaterial(ctx, store.EventGroupingWrite{
				Material:        mat,
				Title:           mat.Title,
				EmbeddingModel:  matModel,
				EmbeddingVector: matVec,
				RecallMode:      recallMode,
				Reason:          "归组输出校验失败，独立建事件",
				Now:             now,
			})
			if createErr != nil {
				return nil, outcomeContinue, createErr
			}
			summary.GroupedEvents++
			return &saved, outcomeContinue, nil
		}
		return nil, outcomeContinue, err
	}

	reviewed := false
	if len(candidates) > 0 {
		reviewCfg, cfgErr := p.store.GetModelConfig(ctx, domain.ModelStepEventReview)
		if cfgErr == nil && reviewCfg.Ready() {
			revDec, revErr := p.gateway.ReviewEventGroup(ctx, mat, candidates, decision)
			if revErr != nil {
				if outcome, handled := classifyBatchStopError(revErr); handled {
					return nil, outcome, nil
				}
				log.Printf("pipeline material %d event_review failed (keeping initial decision): %v", mat.ID, revErr)
			} else {
				decision = revDec
				reviewed = true
			}
		}
	}

	write := store.EventGroupingWrite{
		Material:        mat,
		EventID:         decision.TargetEventID,
		Title:           decision.EventTitle,
		Summary:         decision.EventSummary,
		Relation:        decision.Relation,
		EmbeddingModel:  matModel,
		EmbeddingVector: matVec,
		RecallMode:      recallMode,
		Reviewed:        reviewed,
		Reason:          decision.Reason,
		Now:             now,
	}

	switch decision.Relation {
	case domain.EventRelationRoundup:
		saved, err := p.store.RecordRoundupMaterial(ctx, write)
		if err != nil {
			return nil, outcomeContinue, err
		}
		summary.Roundups++
		return &saved, outcomeContinue, nil

	case domain.EventRelationSameOccurrence, domain.EventRelationSameStory:
		if decision.TargetEventID > 0 {
			saved, err := p.store.AttachMaterialToEvent(ctx, write)
			if err != nil {
				return nil, outcomeContinue, err
			}
			summary.GroupedEvents++
			return &saved, outcomeContinue, nil
		}
	}

	// UNRELATED or unmatched target -> create a new global 事件.
	saved, err := p.store.CreateEventWithMaterial(ctx, write)
	if err != nil {
		return nil, outcomeContinue, err
	}
	summary.GroupedEvents++
	return &saved, outcomeContinue, nil
}

// RefreshHeatSnapshots recalculates 48h decayed heat and records snapshots at clk.Now().
func (p *Processor) RefreshHeatSnapshots(ctx context.Context) (domain.HeatRefreshSummary, error) {
	return p.store.RefreshHeatSnapshots(ctx, p.clk.Now())
}
