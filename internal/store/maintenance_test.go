package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/huiyeo/yao-hot/internal/clock"
	"github.com/huiyeo/yao-hot/internal/domain"
)

// 过期资料候选集的边界，按 spec #11「采集超过 72 小时仍未经过预筛/处理的滞留资料」：
// 预筛过就算处理过，不再成为候选；从未预筛、或仍有未完成的预筛/评分/写作，才成为候选。
// 每一条断言都对应一个会让错误谓词变红的情形，因此换回「只认 enabled 关注领域的预筛」
// 或「预筛过也算候选」都会在这里失败。
func TestExpiredMaterialCandidates(t *testing.T) {
	now := time.Date(2027, 1, 1, 8, 0, 0, 0, clock.ShanghaiLocation)
	ctx := context.Background()
	st, interestID, sourceID := newExpiryFixture(t, now)

	// 停用的关注领域：它的预筛记录仍然算「已处理」，但不再要求新的预筛。
	offID := newInterest(t, st, "停用领域", "off", false)
	offSourceID := newSource(t, st, "只有停用领域的信源", offID)

	// 后挂到已有信源上的启用领域：没有该领域的预筛记录，资料要重新预筛。
	laterID := newInterest(t, st, "后挂领域", "later", true)
	laterSourceID := newSource(t, st, "多领域信源", interestID, laterID)

	prescreen := func(materialID, interest int64, verdict domain.PrescreenVerdict) {
		t.Helper()
		if err := st.SavePrescreenResults(ctx, materialID, []domain.PrescreenRecord{{
			InterestID: interest,
			Verdict:    verdict,
			Reason:     "fixture",
		}}, now); err != nil {
			t.Fatalf("save prescreen %s for material %d: %v", verdict, materialID, err)
		}
	}

	blocked := insertStaleMaterial(t, st, sourceID, "Blocked", now)
	prescreen(blocked, interestID, domain.PrescreenBlock)

	unknown := insertStaleMaterial(t, st, sourceID, "Unknown", now)
	prescreen(unknown, interestID, domain.PrescreenUnknown)

	passed := insertStaleMaterial(t, st, sourceID, "Passed", now)
	prescreen(passed, interestID, domain.PrescreenPass)

	untouched := insertStaleMaterial(t, st, sourceID, "Untouched", now)

	blockedByDisabled := insertStaleMaterial(t, st, offSourceID, "BlockedByDisabled", now)
	prescreen(blockedByDisabled, offID, domain.PrescreenBlock)

	untouchedOnDisabledSource := insertStaleMaterial(t, st, offSourceID, "UntouchedOnDisabledSource", now)

	blockedBeforeLaterInterest := insertStaleMaterial(t, st, laterSourceID, "BlockedBeforeLaterInterest", now)
	prescreen(blockedBeforeLaterInterest, interestID, domain.PrescreenBlock)

	got := expiredCandidateIDs(t, st, now)
	want := []int64{passed, untouched, untouchedOnDisabledSource, blockedBeforeLaterInterest}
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

	interestID := newInterest(t, st, "AI", "ai", true)
	sourceID := newSource(t, st, "Test Source", interestID)
	return st, interestID, sourceID
}

func newInterest(t *testing.T, st *Store, name, slug string, enabled bool) int64 {
	t.Helper()
	interest, err := st.CreateInterest(context.Background(), domain.Interest{
		Name:          name,
		Slug:          slug,
		Enabled:       enabled,
		SelectionMode: domain.SelectionModePerItem,
	}, time.Date(2027, 1, 1, 8, 0, 0, 0, clock.ShanghaiLocation))
	if err != nil {
		t.Fatalf("create interest %s: %v", slug, err)
	}
	return interest.ID
}

func newSource(t *testing.T, st *Store, name string, interestIDs ...int64) int64 {
	t.Helper()
	src, err := st.CreateSource(context.Background(), domain.Source{
		Name:        name,
		Kind:        domain.SourceKindRSS,
		URL:         "https://example.com/" + name + ".xml",
		Tier:        domain.SourceTierMedia,
		Enabled:     true,
		InterestIDs: interestIDs,
	}, time.Date(2027, 1, 1, 8, 0, 0, 0, clock.ShanghaiLocation))
	if err != nil {
		t.Fatalf("create source %s: %v", name, err)
	}
	return src.ID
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
