package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// 只被预筛成 BLOCK/UNKNOWN、从未产生选择的资料，既不会再被候选列举处理，
// 也必须按 72 小时窗口成为过期资料。PASS 的资料仍有未完成的评分，不在此列。
func TestExpiredMaterialCandidatesExcludeScreenedWithoutSelection(t *testing.T) {
	now := time.Date(2027, 1, 1, 8, 0, 0, 0, clock.ShanghaiLocation)
	st, interestID, sourceID := newExpiryFixture(t, now)
	ctx := context.Background()

	blocked := insertStaleMaterial(t, st, sourceID, "Blocked", now)
	unknown := insertStaleMaterial(t, st, sourceID, "Unknown", now)
	passed := insertStaleMaterial(t, st, sourceID, "Passed", now)
	unprescreened := insertStaleMaterial(t, st, sourceID, "Unprescreened", now)

	for _, seed := range []struct {
		id      int64
		verdict domain.PrescreenVerdict
	}{
		{blocked, domain.PrescreenBlock},
		{unknown, domain.PrescreenUnknown},
		{passed, domain.PrescreenPass},
	} {
		if err := st.SavePrescreenResults(ctx, seed.id, []domain.PrescreenRecord{{
			InterestID: interestID,
			Verdict:    seed.verdict,
			Reason:     "fixture",
		}}, now); err != nil {
			t.Fatalf("save prescreen %s: %v", seed.verdict, err)
		}
	}

	got := expiredCandidateIDs(t, st, now)
	want := []int64{passed, unprescreened}
	if len(got) != len(want) {
		t.Fatalf("候选 = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("候选 = %v, want %v", got, want)
		}
	}
}

func expiredCandidateIDs(t *testing.T, st *Store, now time.Time) []int64 {
	t.Helper()
	rows, err := st.expiredMaterialCandidates(context.Background())
	if err != nil {
		t.Fatalf("candidate query: %v", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		var colStr string
		if err := rows.Scan(&id, &colStr); err != nil {
			t.Fatalf("candidate scan: %v", err)
		}
		if now.Sub(parseTimestamp(colStr)) > MaterialExpiryAge {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("candidate rows: %v", err)
	}
	return ids
}

func newExpiryFixture(t *testing.T, now time.Time) (*Store, int64, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "expiry.db"), now)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	interest, err := st.CreateInterest(ctx, domain.Interest{
		Name:          "AI",
		Slug:          "ai",
		Enabled:       true,
		SelectionMode: domain.SelectionModePerItem,
	}, now)
	if err != nil {
		t.Fatalf("create interest: %v", err)
	}

	src, err := st.CreateSource(ctx, domain.Source{
		Name:        "Test Source",
		Kind:        domain.SourceKindRSS,
		URL:         "https://example.com/feed.xml",
		Tier:        domain.SourceTierMedia,
		Enabled:     true,
		InterestIDs: []int64{interest.ID},
	}, now)
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	return st, interest.ID, src.ID
}

func insertStaleMaterial(t *testing.T, st *Store, sourceID int64, title string, now time.Time) int64 {
	t.Helper()
	id, inserted, err := st.InsertMaterialIfNew(context.Background(), domain.Material{
		SourceID:           sourceID,
		Title:              title,
		URL:                "https://example.com/" + title,
		ContentFingerprint: "fingerprint-" + title,
		Body:               "body",
		PublishedAt:        now.Add(-80 * time.Hour),
		CollectedAt:        now.Add(-80 * time.Hour),
	})
	if err != nil || !inserted {
		t.Fatalf("insert material %s: inserted=%v err=%v", title, inserted, err)
	}
	return id
}
